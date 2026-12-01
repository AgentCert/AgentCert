package logcollector

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	argo "github.com/argoproj/argo-workflows/v3/pkg/apis/workflow/v1alpha1"
	litmus "github.com/litmuschaos/chaos-operator/api/litmuschaos/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDiscoveryCorrelatesWorkflowAndChaosPods(t *testing.T) {
	collector := &Collector{queue: make(chan podSource, 4), queued: make(map[string]bool)}
	workflow := &argo.Workflow{
		ObjectMeta: metav1.ObjectMeta{UID: "run-1", Namespace: "litmus", Labels: map[string]string{"workflow_id": "experiment-1"}},
		Status: argo.WorkflowStatus{Nodes: map[string]argo.NodeStatus{
			"step": {ID: "step-pod", Type: argo.NodeTypePod, Phase: argo.NodeRunning},
			"wait": {ID: "wait-pod", Type: argo.NodeTypePod, Phase: argo.NodePending},
		}},
	}
	collector.observeWorkflow(workflow)
	engine := &litmus.ChaosEngine{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faults", Labels: map[string]string{"workflow_run_id": "run-1"},
			Annotations: map[string]string{"step_pod_name": "step-pod"}},
	}
	engine.Status.Experiments = append(engine.Status.Experiments, litmus.ExperimentStatuses{ExpPod: "experiment-pod", Runner: "runner-pod"})
	collector.observeChaosEngine(engine)
	var got []podSource
	for len(collector.queue) > 0 {
		got = append(got, <-collector.queue)
	}
	if len(got) != 3 {
		t.Fatalf("got %d pods, want workflow, experiment, runner: %+v", len(got), got)
	}
	if got[0].PodName != "step-pod" || got[1].NodeID != "step-pod" || got[2].NodeID != "step-pod" {
		t.Fatalf("incorrect run/node correlation: %+v", got)
	}
	collector.observeChaosEngine(engine)
	if len(collector.queue) != 0 {
		t.Fatal("duplicate informer event queued pods twice")
	}
}

func TestNamespaceScopeRecordsUnreachableChaosPods(t *testing.T) {
	collector := &Collector{scope: "namespace", infraNamespace: "infra", queue: make(chan podSource, 4), queued: make(map[string]bool)}
	workflow := &argo.Workflow{
		ObjectMeta: metav1.ObjectMeta{UID: "run-1", Namespace: "infra", Labels: map[string]string{"workflow_id": "experiment-1"}},
		Status: argo.WorkflowStatus{Nodes: map[string]argo.NodeStatus{
			"fault": {ID: "step-pod", Type: argo.NodeTypePod, Phase: argo.NodeRunning,
				Inputs: &argo.Inputs{Artifacts: []argo.Artifact{{ArtifactLocation: argo.ArtifactLocation{Raw: &argo.RawArtifact{Data: "kind: ChaosEngine\nmetadata:\n  namespace: external\n"}}}}}},
		}},
	}
	collector.observeWorkflow(workflow)
	if len(collector.queue) != 3 {
		t.Fatalf("want workflow pod plus two partial chaos streams, got %d", len(collector.queue))
	}
	<-collector.queue // workflow main pod
	for i := 0; i < 2; i++ {
		source := <-collector.queue
		if !source.Unsupported || source.Namespace != "external" || source.NodeID != "step-pod" {
			t.Fatalf("unexpected inaccessible namespace marker: %+v", source)
		}
	}
	base := streamKey{RunID: "run-1", NodeID: "step-pod", PodUID: "step-pod", PodName: "step-pod",
		Namespace: "external", Container: "unknown", Source: "EXPERIMENT"}
	runner := base
	runner.Source = "RUNNER"
	if base.directory() == runner.directory() {
		t.Fatal("experiment and runner partial records share a spool path")
	}
}

func TestConsumeSpoolsLargeLineAndResumesWithoutDuplication(t *testing.T) {
	localSpool, err := newSpool(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	collector := &Collector{spool: localSpool}
	key := streamKey{RunID: "run", NodeID: "node", PodUID: "uid", PodName: "pod", Namespace: "ns", Container: "main", Source: "WORKFLOW"}
	stamp := "2026-11-23T01:02:03.123456789Z"
	message := strings.Repeat("x", maxChunkBytes+100) + "\nsecond line\n"
	input := stamp + " " + strings.Repeat("x", maxChunkBytes+100) + "\n" + stamp + " second line\n"
	state, err := collector.consume(context.Background(), key, cursor{}, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if state.NextSequence < 2 || state.TimestampCount != 2 {
		t.Fatalf("incorrect cursor after large line: %+v", state)
	}
	got := queuedContent(t, localSpool, key)
	if got != message {
		t.Fatalf("captured %d bytes, want %d", len(got), len(message))
	}
	state, err = collector.consume(context.Background(), key, state, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if state.NextSequence != 2 || queuedContent(t, localSpool, key) != message {
		t.Fatal("replaying same Kubernetes log duplicated archived bytes")
	}
}

func TestConsumeResumesInsideLargeLine(t *testing.T) {
	localSpool, err := newSpool(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	collector := &Collector{spool: localSpool}
	key := streamKey{RunID: "run", NodeID: "node", PodUID: "uid", PodName: "pod", Namespace: "ns", Container: "main", Source: "WORKFLOW"}
	stamp := "2026-11-23T01:02:03Z"
	line := strings.Repeat("x", maxChunkBytes+100) + "\n"
	state := cursor{NextSequence: 1, LastTimestamp: stamp, TimestampCount: 1, LineOffset: maxChunkBytes}
	resumed, err := collector.consume(context.Background(), key, state, strings.NewReader(stamp+" "+line))
	if err != nil {
		t.Fatal(err)
	}
	if resumed.NextSequence != 2 || resumed.LineOffset != 0 || queuedContent(t, localSpool, key) != line[maxChunkBytes:] {
		t.Fatalf("resumed line incorrectly: state=%+v", resumed)
	}
}

func TestOversizedLogLineReturnsCaptureError(t *testing.T) {
	localSpool, err := newSpool(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	collector := &Collector{spool: localSpool}
	key := streamKey{RunID: "run", NodeID: "node", PodUID: "uid", PodName: "pod", Namespace: "ns", Container: "main", Source: "WORKFLOW"}
	_, err = collector.consume(context.Background(), key, cursor{}, strings.NewReader(strings.Repeat("x", maxLogLineBytes+1)))
	if err != errLogLineTooLong {
		t.Fatalf("want explicit oversized-line error, got %v", err)
	}
}

func TestSpoolRetainsChunkUntilGraphQLAcknowledges(t *testing.T) {
	localSpool, err := newSpool(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	key := streamKey{RunID: "run", NodeID: "node", PodUID: "uid", PodName: "pod", Namespace: "ns", Container: "main", Source: "WORKFLOW"}
	content, digest := encodeContent([]byte("gzip content"))
	chunk := logChunk{Key: key, Sequence: 0, ContentBase64: content, SHA256: digest,
		Status: "CAPTURING", Cursor: cursor{NextSequence: 1, LastTimestamp: "2026-11-23T01:02:03Z", TimestampCount: 1}}
	if err := localSpool.enqueue(context.Background(), chunk); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			io.WriteString(w, `{"errors":[{"message":"temporary storage outage"}]}`)
			return
		}
		io.WriteString(w, `{"data":{"ingestRunLogChunk":{"streamID":"stream-1","sequence":0,"accepted":true}}}`)
	}))
	defer server.Close()
	identity := map[string]string{"INFRA_ID": "infra", "ACCESS_KEY": "key", "VERSION": "v1"}
	if _, err := localSpool.uploadOnce(context.Background(), server.URL, identity, server.Client()); err == nil {
		t.Fatal("GraphQL error must not acknowledge or delete queued log")
	}
	if _, err := os.Stat(localSpool.pendingPath(key, 0)); err != nil {
		t.Fatalf("queued chunk lost after failed upload: %v", err)
	}
	if _, err := localSpool.uploadOnce(context.Background(), server.URL, identity, server.Client()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(localSpool.pendingPath(key, 0)); !os.IsNotExist(err) {
		t.Fatalf("acknowledged chunk still queued: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(localSpool.pendingPath(key, 0))); !os.IsNotExist(err) {
		t.Fatalf("empty pending directory was retained after acknowledgement: %v", err)
	}
	restarted, err := newSpool(localSpool.dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	state, err := restarted.loadCursor(key)
	if err != nil || state.NextSequence != 1 {
		t.Fatalf("cursor did not survive restart: %+v, %v", state, err)
	}
}

func TestSpoolPrunesOnlyOldUnreferencedTerminalCursors(t *testing.T) {
	localSpool, err := newSpool(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	base := streamKey{RunID: "run", NodeID: "node", PodUID: "uid", PodName: "pod", Namespace: "ns", Container: "main", Source: "WORKFLOW"}
	old := time.Now().Add(-48 * time.Hour)
	cutoff := time.Now().Add(-cursorRetention)
	key := func(name string) streamKey {
		item := base
		item.PodName, item.PodUID = name, name
		return item
	}
	completed := key("completed")
	protected := key("protected")
	recent := key("recent")
	pending := key("pending")
	abandoned := key("abandoned")
	legacy := key("legacy")
	writeCursor := func(key streamKey, state cursor, when time.Time) {
		t.Helper()
		data, err := json.Marshal(cursorRecord{cursor: state, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		path := localSpool.cursorPath(key)
		if err := writeAtomic(path, data); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []streamKey{completed, protected, pending} {
		writeCursor(item, cursor{NextSequence: 1, Status: "COMPLETE"}, old)
	}
	writeCursor(recent, cursor{NextSequence: 1, Status: "COMPLETE"}, time.Now())
	writeCursor(abandoned, cursor{NextSequence: 1, Status: "CAPTURING"}, old)
	legacyData, err := json.Marshal(cursor{NextSequence: 1, Status: "COMPLETE"})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(localSpool.cursorPath(legacy), legacyData); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(localSpool.cursorPath(legacy), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(localSpool.pendingPath(pending, 0)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(localSpool.pendingPath(pending, 0), []byte(`{"queued":true}`)); err != nil {
		t.Fatal(err)
	}
	active := podSource{RunID: protected.RunID, NodeID: protected.NodeID, PodName: protected.PodName,
		Namespace: protected.Namespace, Source: protected.Source}
	items, err := localSpool.pruneStale(cutoff, map[string]struct{}{active.id(): {}})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Key != abandoned {
		t.Fatalf("expected only abandoned capture to be finalized, got %+v", items)
	}
	if _, err := os.Stat(localSpool.cursorPath(completed)); !os.IsNotExist(err) {
		t.Fatalf("unreferenced completed cursor was not pruned: %v", err)
	}
	for _, item := range []streamKey{protected, recent, pending, abandoned, legacy} {
		if _, err := os.Stat(localSpool.cursorPath(item)); err != nil {
			t.Fatalf("cursor %s should be retained: %v", item.PodName, err)
		}
	}
	collector := &Collector{spool: localSpool}
	collector.finish(context.Background(), abandoned, items[0].State, "PARTIAL")
	state, err := localSpool.loadCursor(abandoned)
	if err != nil || state.Status != "PARTIAL" || state.NextSequence != 2 {
		t.Fatalf("abandoned capture did not become partial: %+v, %v", state, err)
	}
	if _, err := os.Stat(localSpool.pendingPath(abandoned, 1)); err != nil {
		t.Fatalf("partial status update was not queued: %v", err)
	}
}

func TestSpoolRemovesStaleInterruptedWrites(t *testing.T) {
	localSpool, err := newSpool(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(localSpool.dir, "pending", "stale-stream")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(path, ".pending-crashed")
	if err := os.WriteFile(temp, []byte("interrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * staleTempAge)
	if err := os.Chtimes(temp, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := localSpool.uploadOnce(context.Background(), "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale interrupted write and empty directory were retained: %v", err)
	}
}

func TestSendChunkOmitsMissingTimestamps(t *testing.T) {
	key := streamKey{RunID: "run", NodeID: "node", PodUID: "uid", PodName: "pod", Namespace: "ns", Container: "main", Source: "WORKFLOW"}
	identity := map[string]string{"INFRA_ID": "infra", "ACCESS_KEY": "key", "VERSION": "v1"}
	received := make(chan map[string]interface{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Variables struct {
				Request map[string]interface{} `json:"request"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode GraphQL request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- request.Variables.Request
		io.WriteString(w, `{"data":{"ingestRunLogChunk":{"streamID":"stream-1","sequence":0,"accepted":true}}}`)
	}))
	defer server.Close()
	_, digest := encodeContent(nil)
	terminal := logChunk{Key: key, Sequence: 0, SHA256: digest, Status: "COMPLETE"}
	if err := sendChunk(context.Background(), server.URL, identity, server.Client(), terminal); err != nil {
		t.Fatal(err)
	}
	first := <-received
	if _, ok := first["startedAt"]; ok {
		t.Fatal("terminal update sent an empty startedAt")
	}
	if _, ok := first["finishedAt"]; ok {
		t.Fatal("terminal update sent an empty finishedAt")
	}
	withTimestamps := terminal
	withTimestamps.StartedAt = "2026-11-23T01:02:03Z"
	withTimestamps.FinishedAt = "2026-11-23T01:02:04Z"
	if err := sendChunk(context.Background(), server.URL, identity, server.Client(), withTimestamps); err != nil {
		t.Fatal(err)
	}
	second := <-received
	if second["startedAt"] != withTimestamps.StartedAt || second["finishedAt"] != withTimestamps.FinishedAt {
		t.Fatalf("real timestamps were omitted: %+v", second)
	}
}

func queuedContent(t *testing.T, localSpool *spool, key streamKey) string {
	t.Helper()
	files, err := os.ReadDir(filepath.Join(localSpool.dir, "pending", key.directory()))
	if err != nil {
		t.Fatal(err)
	}
	var result strings.Builder
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(localSpool.dir, "pending", key.directory(), file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var chunk logChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			t.Fatal(err)
		}
		compressed, err := base64.StdEncoding.DecodeString(chunk.ContentBase64)
		if err != nil {
			t.Fatal(err)
		}
		reader, err := gzip.NewReader(strings.NewReader(string(compressed)))
		if err != nil {
			t.Fatal(err)
		}
		plain, err := io.ReadAll(reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		result.Write(plain)
	}
	return result.String()
}
