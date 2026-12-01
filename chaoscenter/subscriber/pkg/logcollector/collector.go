package logcollector

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	argo "github.com/argoproj/argo-workflows/v3/pkg/apis/workflow/v1alpha1"
	argoInformers "github.com/argoproj/argo-workflows/v3/pkg/client/informers/externalversions"
	litmus "github.com/litmuschaos/chaos-operator/api/litmuschaos/v1alpha1"
	litmusInformers "github.com/litmuschaos/chaos-operator/pkg/client/informers/externalversions"
	"github.com/sirupsen/logrus"
	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	argoClient "github.com/argoproj/argo-workflows/v3/pkg/client/clientset/versioned"
	litmusClient "github.com/litmuschaos/chaos-operator/pkg/client/clientset/versioned"
)

const (
	defaultSpoolDir   = "/var/lib/ace-run-logs"
	defaultWorkers    = 32
	queueSize         = 2048
	missingPodTimeout = 30 * time.Second
	informerResync    = 30 * time.Second
	logRetryDelay     = 2 * time.Second
	maxLogLineBytes   = 1 << 20
	cursorRetention   = 24 * time.Hour
	cleanupInterval   = time.Hour
)

var errLogLineTooLong = errors.New("pod log line exceeds 1 MiB capture limit")

type podSource struct {
	RunID       string
	NodeID      string
	PodName     string
	Namespace   string
	Source      string
	Unsupported bool
}

func (s podSource) id() string {
	return s.RunID + "\x00" + s.NodeID + "\x00" + s.Namespace + "\x00" + s.PodName + "\x00" + s.Source
}

type Collector struct {
	identity       map[string]string
	endpoint       string
	scope          string
	infraNamespace string
	kube           kubernetes.Interface
	argo           argoClient.Interface
	litmus         litmusClient.Interface
	spool          *spool
	http           *http.Client
	workerCount    int
	queue          chan podSource
	mu             sync.Mutex
	queued         map[string]bool
	informerMu     sync.RWMutex
	workflowCache  cache.SharedIndexInformer
	chaosCache     cache.SharedIndexInformer
}

// New creates a collector after the subscriber has received its current infra access key.
func New(config *rest.Config, identity map[string]string) (*Collector, error) {
	if identity["INFRA_ID"] == "" || identity["ACCESS_KEY"] == "" || identity["SERVER_ADDR"] == "" {
		return nil, errors.New("log collector requires infra identity and GraphQL endpoint")
	}
	kube, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	argoSet, err := argoClient.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	litmusSet, err := litmusClient.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	dir := os.Getenv("ACE_LOG_SPOOL_DIR")
	if dir == "" {
		dir = defaultSpoolDir
	}
	maxBytes := int64(defaultSpoolMaxBytes)
	if raw := os.Getenv("ACE_LOG_SPOOL_MAX_BYTES"); raw != "" {
		maxBytes, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid ACE_LOG_SPOOL_MAX_BYTES: %w", err)
		}
	}
	localSpool, err := newSpool(dir, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("initialize log spool: %w", err)
	}
	workerCount := defaultWorkers
	if raw := os.Getenv("ACE_LOG_CAPTURE_WORKERS"); raw != "" {
		workerCount, err = strconv.Atoi(raw)
		if err != nil || workerCount < 1 || workerCount > 256 {
			return nil, errors.New("ACE_LOG_CAPTURE_WORKERS must be between 1 and 256")
		}
	}
	return &Collector{
		identity:       identity,
		endpoint:       identity["SERVER_ADDR"],
		scope:          identity["INFRA_SCOPE"],
		infraNamespace: identity["INFRA_NAMESPACE"],
		kube:           kube,
		argo:           argoSet,
		litmus:         litmusSet,
		spool:          localSpool,
		http:           &http.Client{Timeout: 20 * time.Second, Transport: http.DefaultTransport},
		workerCount:    workerCount,
		queue:          make(chan podSource, queueSize),
		queued:         make(map[string]bool),
	}, nil
}

func (c *Collector) Run(ctx context.Context) {
	var wait sync.WaitGroup
	for i := 0; i < c.workerCount; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			c.work(ctx)
		}()
	}
	go c.upload(ctx)
	go c.watchWorkflows(ctx)
	go c.watchChaosEngines(ctx)
	<-ctx.Done()
	wait.Wait()
}

func (c *Collector) enqueue(source podSource) {
	if source.RunID == "" || source.NodeID == "" || source.Namespace == "" || source.PodName == "" {
		return
	}
	key := source.id()
	c.mu.Lock()
	if c.queued[key] {
		c.mu.Unlock()
		return
	}
	c.queued[key] = true
	c.mu.Unlock()
	select {
	case c.queue <- source:
	default:
		c.mu.Lock()
		delete(c.queued, key)
		c.mu.Unlock()
		logrus.WithField("pod", source.PodName).Warn("log capture queue full; informer resync will retry")
	}
}

func (c *Collector) watchWorkflows(ctx context.Context) {
	options := []argoInformers.SharedInformerOption{
		argoInformers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.LabelSelector = "infra_id=" + c.identity["INFRA_ID"]
		}),
	}
	if strings.EqualFold(c.scope, "namespace") {
		options = append(options, argoInformers.WithNamespace(c.infraNamespace))
	}
	factory := argoInformers.NewSharedInformerFactoryWithOptions(c.argo, informerResync, options...)
	informer := factory.Argoproj().V1alpha1().Workflows().Informer()
	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(value interface{}) { c.observeWorkflow(value.(*argo.Workflow)) },
		UpdateFunc: func(_, value interface{}) { c.observeWorkflow(value.(*argo.Workflow)) },
	})
	c.informerMu.Lock()
	c.workflowCache = informer
	c.informerMu.Unlock()
	informer.Run(ctx.Done())
}

func (c *Collector) observeWorkflow(workflow *argo.Workflow) {
	for _, source := range c.workflowSources(workflow) {
		c.enqueue(source)
	}
}

func (c *Collector) workflowSources(workflow *argo.Workflow) []podSource {
	if workflow.Labels["workflow_id"] == "" || workflow.UID == "" {
		return nil
	}
	var sources []podSource
	for _, node := range workflow.Status.Nodes {
		if node.Type != argo.NodeTypePod || node.ID == "" || string(node.Phase) == "Pending" {
			continue
		}
		sources = append(sources, podSource{
			RunID: string(workflow.UID), NodeID: node.ID, PodName: node.ID,
			Namespace: workflow.Namespace, Source: "WORKFLOW",
		})
		if strings.EqualFold(c.scope, "namespace") {
			sources = append(sources, c.unreachableChaosPods(string(workflow.UID), node)...)
		}
	}
	return sources
}

func (c *Collector) unreachableChaosPods(runID string, node argo.NodeStatus) []podSource {
	if node.Inputs == nil {
		return nil
	}
	var sources []podSource
	for _, artifact := range node.Inputs.Artifacts {
		if artifact.Raw == nil {
			continue
		}
		var manifest struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Namespace string `yaml:"namespace"`
			} `yaml:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(artifact.Raw.Data), &manifest); err != nil || !strings.EqualFold(manifest.Kind, "ChaosEngine") {
			continue
		}
		if manifest.Metadata.Namespace == "" || manifest.Metadata.Namespace == c.infraNamespace {
			continue
		}
		for _, source := range []string{"EXPERIMENT", "RUNNER"} {
			sources = append(sources, podSource{RunID: runID, NodeID: node.ID, PodName: node.ID,
				Namespace: manifest.Metadata.Namespace, Source: source, Unsupported: true})
		}
	}
	return sources
}

func (c *Collector) watchChaosEngines(ctx context.Context) {
	options := []litmusInformers.SharedInformerOption{
		litmusInformers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.LabelSelector = "infra_id=" + c.identity["INFRA_ID"] + ",workflow_run_id"
		}),
	}
	if strings.EqualFold(c.scope, "namespace") {
		options = append(options, litmusInformers.WithNamespace(c.infraNamespace))
	}
	factory := litmusInformers.NewSharedInformerFactoryWithOptions(c.litmus, informerResync, options...)
	informer := factory.Litmuschaos().V1alpha1().ChaosEngines().Informer()
	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(value interface{}) { c.observeChaosEngine(value.(*litmus.ChaosEngine)) },
		UpdateFunc: func(_, value interface{}) { c.observeChaosEngine(value.(*litmus.ChaosEngine)) },
	})
	c.informerMu.Lock()
	c.chaosCache = informer
	c.informerMu.Unlock()
	informer.Run(ctx.Done())
}

func (c *Collector) observeChaosEngine(engine *litmus.ChaosEngine) {
	for _, source := range c.chaosSources(engine) {
		c.enqueue(source)
	}
}

func (c *Collector) chaosSources(engine *litmus.ChaosEngine) []podSource {
	runID := engine.Labels["workflow_run_id"]
	nodeID := engine.Annotations["step_pod_name"]
	if runID == "" || nodeID == "" {
		return nil
	}
	var sources []podSource
	for _, experiment := range engine.Status.Experiments {
		if experiment.ExpPod != "" {
			sources = append(sources, podSource{RunID: runID, NodeID: nodeID, PodName: experiment.ExpPod,
				Namespace: engine.Namespace, Source: "EXPERIMENT"})
		}
		if experiment.Runner != "" {
			sources = append(sources, podSource{RunID: runID, NodeID: nodeID, PodName: experiment.Runner,
				Namespace: engine.Namespace, Source: "RUNNER"})
		}
	}
	return sources
}

func (c *Collector) work(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case source := <-c.queue:
			c.capturePod(ctx, source)
			c.mu.Lock()
			delete(c.queued, source.id())
			c.mu.Unlock()
		}
	}
}

func (c *Collector) capturePod(ctx context.Context, source podSource) {
	if source.Unsupported {
		key := streamKey{RunID: source.RunID, NodeID: source.NodeID, PodUID: source.PodName,
			PodName: source.PodName, Namespace: source.Namespace, Container: "unknown", Source: source.Source}
		logrus.WithFields(logrus.Fields{"node": source.NodeID, "namespace": source.Namespace}).Warn("namespace-scoped subscriber cannot capture chaos pod logs outside its namespace")
		c.finish(ctx, key, cursor{}, "PARTIAL")
		return
	}
	deadline := time.Now().Add(missingPodTimeout)
	for {
		pod, err := c.kube.CoreV1().Pods(source.Namespace).Get(ctx, source.PodName, metav1.GetOptions{})
		if err == nil {
			containers := pod.Spec.Containers
			var wait sync.WaitGroup
			if len(containers) == 0 {
				key := streamKey{RunID: source.RunID, NodeID: source.NodeID, PodUID: string(pod.UID),
					PodName: source.PodName, Namespace: source.Namespace, Container: "unknown", Source: source.Source}
				c.finish(ctx, key, cursor{}, "PARTIAL")
				return
			}
			if source.Source == "WORKFLOW" {
				containers = nil
				for _, container := range pod.Spec.Containers {
					if container.Name == "main" {
						containers = []corev1.Container{container}
						break
					}
				}
				if len(containers) == 0 && len(pod.Spec.Containers) > 0 {
					containers = pod.Spec.Containers[:1]
				}
			}
			for _, container := range containers {
				key := streamKey{RunID: source.RunID, NodeID: source.NodeID, PodUID: string(pod.UID),
					PodName: source.PodName, Namespace: source.Namespace, Container: container.Name, Source: source.Source}
				// Containers can finish and disappear together; collect them concurrently.
				wait.Add(1)
				go func() {
					defer wait.Done()
					c.captureContainer(ctx, key)
				}()
			}
			wait.Wait()
			return
		}
		if time.Now().After(deadline) {
			logrus.WithError(err).WithField("pod", source.PodName).Warn("pod vanished before log capture")
			key := streamKey{RunID: source.RunID, NodeID: source.NodeID, PodUID: source.PodName,
				PodName: source.PodName, Namespace: source.Namespace, Container: "unknown", Source: source.Source}
			c.finish(ctx, key, cursor{}, "PARTIAL")
			return
		}
		if !pause(ctx, logRetryDelay) {
			return
		}
	}
}

func (c *Collector) captureContainer(ctx context.Context, key streamKey) {
	state, err := c.spool.loadCursor(key)
	if err != nil {
		logrus.WithError(err).WithField("pod", key.PodName).Error("load log capture cursor")
		return
	}
	if state.Status == "COMPLETE" || state.Status == "PARTIAL" {
		return
	}
	for {
		options := &corev1.PodLogOptions{Container: key.Container, Follow: true, Timestamps: true}
		if state.LastTimestamp != "" {
			if timestamp, err := time.Parse(time.RFC3339Nano, state.LastTimestamp); err == nil {
				before := metav1.NewTime(timestamp.Add(-time.Nanosecond))
				options.SinceTime = &before
			}
		}
		stream, err := c.kube.CoreV1().Pods(key.Namespace).GetLogs(key.PodName, options).Stream(ctx)
		if err == nil {
			state, err = c.consume(ctx, key, state, stream)
			stream.Close()
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errLogLineTooLong) {
			logrus.WithError(err).WithField("pod", key.PodName).Warn("log capture stopped on oversized line")
			c.finish(ctx, key, state, "PARTIAL")
			return
		}
		pod, getErr := c.kube.CoreV1().Pods(key.Namespace).Get(ctx, key.PodName, metav1.GetOptions{})
		if getErr == nil && (pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed) && err == nil {
			c.finish(ctx, key, state, "COMPLETE")
			return
		}
		if getErr == nil && (pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed) && err != nil {
			logrus.WithError(err).WithField("pod", key.PodName).Warn("terminal pod logs could not be read")
			c.finish(ctx, key, state, "PARTIAL")
			return
		}
		if getErr != nil {
			logrus.WithError(getErr).WithField("pod", key.PodName).Warn("pod removed before log capture finished")
			c.finish(ctx, key, state, "PARTIAL")
			return
		}
		if err != nil {
			logrus.WithError(err).WithField("pod", key.PodName).Warn("log stream interrupted; retrying")
		}
		if !pause(ctx, logRetryDelay) {
			return
		}
	}
}

func (c *Collector) consume(ctx context.Context, key streamKey, state cursor, stream io.Reader) (cursor, error) {
	lines := make(chan []byte, 64)
	readErrors := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stream)
		scanner.Buffer(make([]byte, 64<<10), maxLogLineBytes)
		for scanner.Scan() {
			line := append([]byte(nil), scanner.Bytes()...)
			select {
			case lines <- line:
			case <-done:
				return
			case <-ctx.Done():
				readErrors <- ctx.Err()
				return
			}
		}
		if err := scanner.Err(); err != nil && strings.Contains(err.Error(), "token too long") {
			readErrors <- errLogLineTooLong
		} else {
			readErrors <- err
		}
	}()
	resumeTimestamp, resumeCount, resumeOffset, seenResume := state.LastTimestamp, state.TimestampCount, state.LineOffset, 0
	bufferState := state
	var buffer bytes.Buffer
	var startedAt, finishedAt string
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	flush := func(writeCtx context.Context) error {
		if buffer.Len() == 0 {
			return nil
		}
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		if _, err := writer.Write(buffer.Bytes()); err != nil {
			return err
		}
		if err := writer.Close(); err != nil {
			return err
		}
		content, digest := encodeContent(compressed.Bytes())
		next := bufferState
		next.NextSequence++
		chunk := logChunk{Key: key, Sequence: state.NextSequence, ContentBase64: content, SHA256: digest,
			StartedAt: startedAt, FinishedAt: finishedAt, Status: "CAPTURING", Cursor: next}
		if err := c.spool.enqueue(writeCtx, chunk); err != nil {
			return err
		}
		state = next
		bufferState = next
		buffer.Reset()
		startedAt, finishedAt = "", ""
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := flush(shutdown); err != nil {
				logrus.WithError(err).WithField("pod", key.PodName).Warn("could not spool buffered logs during shutdown")
			}
			cancel()
			return state, ctx.Err()
		case <-ticker.C:
			if err := flush(ctx); err != nil {
				return state, err
			}
		case line, ok := <-lines:
			if !ok {
				if err := flush(ctx); err != nil {
					return state, err
				}
				return state, <-readErrors
			}
			stamp, content := splitTimestamp(line)
			content = append(content, '\n')
			lineOffset := 0
			resumingLine := false
			if stamp != "" && resumeTimestamp != "" {
				switch timestampOrder(stamp, resumeTimestamp) {
				case -1:
					continue
				case 0:
					seenResume++
					if seenResume < resumeCount || (seenResume == resumeCount && resumeOffset == 0) {
						continue
					}
					if seenResume == resumeCount {
						if resumeOffset > len(content) {
							return state, errors.New("saved log line offset exceeds current line")
						}
						content = content[resumeOffset:]
						lineOffset = resumeOffset
						resumingLine = true
					}
				}
			}
			if stamp != "" {
				if !resumingLine {
					if timestampOrder(stamp, bufferState.LastTimestamp) == 0 {
						bufferState.TimestampCount++
					} else {
						bufferState.LastTimestamp = stamp
						bufferState.TimestampCount = 1
					}
				}
				if startedAt == "" {
					startedAt = stamp
				}
				finishedAt = stamp
			}
			for len(content) > 0 {
				space := maxChunkBytes - buffer.Len()
				if space == 0 {
					if err := flush(ctx); err != nil {
						return state, err
					}
					space = maxChunkBytes
				}
				if len(content) < space {
					space = len(content)
				}
				buffer.Write(content[:space])
				content = content[space:]
				lineOffset += space
				bufferState.LineOffset = lineOffset
				if len(content) == 0 {
					bufferState.LineOffset = 0
				}
			}
		}
	}
}

func splitTimestamp(line []byte) (string, []byte) {
	index := bytes.IndexByte(line, ' ')
	if index < 0 {
		return "", line
	}
	stamp := string(line[:index])
	parsed, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return "", line
	}
	return parsed.UTC().Format(time.RFC3339Nano), line[index+1:]
}

func timestampOrder(left, right string) int {
	if left == "" || right == "" {
		return 1
	}
	a, errA := time.Parse(time.RFC3339Nano, left)
	b, errB := time.Parse(time.RFC3339Nano, right)
	if errA != nil || errB != nil {
		return 1
	}
	if a.Before(b) {
		return -1
	}
	if a.Equal(b) {
		return 0
	}
	return 1
}

func (c *Collector) finish(ctx context.Context, key streamKey, state cursor, status string) {
	if saved, err := c.spool.loadCursor(key); err == nil {
		if saved.Status == "COMPLETE" || saved.Status == "PARTIAL" {
			return
		}
		if saved.NextSequence > state.NextSequence {
			state = saved
		}
	} else {
		logrus.WithError(err).WithField("pod", key.PodName).Error("load final log capture cursor")
		return
	}
	state.Status = status
	state.NextSequence++
	_, digest := encodeContent(nil)
	if err := c.spool.enqueue(ctx, logChunk{Key: key, Sequence: state.NextSequence - 1, SHA256: digest,
		Status: status, Cursor: state}); err != nil {
		logrus.WithError(err).WithField("pod", key.PodName).Error("record final log capture state")
	}
}

func (c *Collector) upload(ctx context.Context) {
	var lastCleanup time.Time
	for ctx.Err() == nil {
		if time.Since(lastCleanup) >= cleanupInterval {
			if protected, ready := c.protectedSources(); ready {
				abandoned, err := c.spool.pruneStale(time.Now().Add(-cursorRetention), protected)
				if err != nil {
					logrus.WithError(err).Warn("could not prune stale log cursors")
				}
				for _, item := range abandoned {
					logrus.WithFields(logrus.Fields{"run": item.Key.RunID, "pod": item.Key.PodName}).Warn("marking abandoned log capture partial")
					c.finish(ctx, item.Key, item.State, "PARTIAL")
				}
				lastCleanup = time.Now()
			}
		}
		uploaded, err := c.spool.uploadOnce(ctx, c.endpoint, c.identity, c.http)
		if err != nil && !errors.Is(err, context.Canceled) {
			logrus.WithError(err).Warn("log upload pending; retrying")
		}
		if !uploaded && !pause(ctx, logRetryDelay) {
			return
		}
	}
}

// The informer stores protect cursors while their source objects can still
// produce replay events, including the periodic resync of completed runs.
func (c *Collector) protectedSources() (map[string]struct{}, bool) {
	c.informerMu.RLock()
	workflow, chaos := c.workflowCache, c.chaosCache
	c.informerMu.RUnlock()
	if workflow == nil || chaos == nil || !workflow.HasSynced() || !chaos.HasSynced() {
		return nil, false
	}
	protected := make(map[string]struct{})
	for _, item := range workflow.GetStore().List() {
		if value, ok := item.(*argo.Workflow); ok {
			for _, source := range c.workflowSources(value) {
				protected[source.id()] = struct{}{}
			}
		}
	}
	for _, item := range chaos.GetStore().List() {
		if value, ok := item.(*litmus.ChaosEngine); ok {
			for _, source := range c.chaosSources(value) {
				protected[source.id()] = struct{}{}
			}
		}
	}
	c.mu.Lock()
	for id := range c.queued {
		protected[id] = struct{}{}
	}
	c.mu.Unlock()
	return protected, true
}

func pause(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
