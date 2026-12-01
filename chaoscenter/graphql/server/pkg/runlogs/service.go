package runlogs

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/graph/model"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	maxCompressedBytes = 128 << 10
	maxTextBytes       = 1 << 20
	defaultPageSize    = 20
	maxPageSize        = 100
	maxStreamsPerNode  = 256
	streamsCollection  = "runLogStreams"
	chunksCollection   = "runLogChunks"
)

type Service struct {
	db        *mongo.Database
	objects   *minio.Client
	bucket    string
	retention time.Duration
}

type streamRecord struct {
	ID               string                    `bson:"_id"`
	ProjectID        string                    `bson:"project_id"`
	RunID            string                    `bson:"run_id"`
	InfraID          string                    `bson:"infra_id"`
	NodeID           string                    `bson:"node_id"`
	PodUID           string                    `bson:"pod_uid"`
	PodName          string                    `bson:"pod_name"`
	Namespace        string                    `bson:"namespace"`
	Container        string                    `bson:"container"`
	Source           model.RunLogSource        `bson:"source"`
	Status           model.RunLogCaptureStatus `bson:"status"`
	TerminalSequence *int                      `bson:"terminal_sequence,omitempty"`
	ExpiresAt        time.Time                 `bson:"expires_at"`
}

type chunkRecord struct {
	ID         string    `bson:"_id"`
	StreamID   string    `bson:"stream_id"`
	Sequence   int       `bson:"sequence"`
	ObjectKey  string    `bson:"object_key"`
	SHA256     string    `bson:"sha256"`
	RawBytes   int       `bson:"raw_bytes"`
	StartedAt  *string   `bson:"started_at,omitempty"`
	FinishedAt *string   `bson:"finished_at,omitempty"`
	ExpiresAt  time.Time `bson:"expires_at"`
}

func NewService(db *mongo.Database) (*Service, error) {
	endpoint := strings.TrimSpace(os.Getenv("ACE_RUN_LOGS_S3_ENDPOINT"))
	bucket := strings.TrimSpace(os.Getenv("ACE_RUN_LOGS_S3_BUCKET"))
	accessKey := strings.TrimSpace(os.Getenv("ACE_RUN_LOGS_S3_ACCESS_KEY"))
	secretKey := strings.TrimSpace(os.Getenv("ACE_RUN_LOGS_S3_SECRET_KEY"))
	if endpoint == "" || bucket == "" || accessKey == "" || secretKey == "" {
		return nil, errors.New("run log object storage requires endpoint, bucket, access key, and secret key")
	}
	useSSL, err := strconv.ParseBool(defaultString(os.Getenv("ACE_RUN_LOGS_S3_USE_SSL"), "false"))
	if err != nil {
		return nil, fmt.Errorf("invalid ACE_RUN_LOGS_S3_USE_SSL: %w", err)
	}
	retentionDays, err := strconv.Atoi(defaultString(os.Getenv("ACE_RUN_LOGS_RETENTION_DAYS"), "7"))
	if err != nil || retentionDays < 1 || retentionDays > 3650 {
		return nil, errors.New("ACE_RUN_LOGS_RETENTION_DAYS must be between 1 and 3650")
	}
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
	})
	if err != nil {
		return nil, fmt.Errorf("configure run log object storage: %w", err)
	}
	s := &Service{db: db, objects: client, bucket: bucket, retention: time.Duration(retentionDays) * 24 * time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.ensureIndexes(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func defaultString(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return strings.TrimSpace(value)
}

func (s *Service) ensureIndexes(ctx context.Context) error {
	if _, err := s.db.Collection(streamsCollection).Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "project_id", Value: 1}, {Key: "run_id", Value: 1}, {Key: "node_id", Value: 1}}},
		{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)},
	}); err != nil {
		return fmt.Errorf("index run log streams: %w", err)
	}
	if _, err := s.db.Collection(chunksCollection).Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "stream_id", Value: 1}, {Key: "sequence", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)},
	}); err != nil {
		return fmt.Errorf("index run log chunks: %w", err)
	}
	return nil
}

func streamID(infraID string, request model.RunLogChunkInput) string {
	parts := []string{infraID, request.ExperimentRunID, request.NodeID, request.PodUID, request.PodName, request.Namespace, request.Container, string(request.Source)}
	hash := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(hash[:])
}

func decodeChunk(encoded, checksum string) ([]byte, int, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(maxCompressedBytes) {
		return nil, 0, errors.New("compressed log chunk exceeds 128 KiB")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) > maxCompressedBytes {
		return nil, 0, errors.New("invalid or oversized log chunk encoding")
	}
	hash := sha256.Sum256(data)
	if hex.EncodeToString(hash[:]) != checksum {
		return nil, 0, errors.New("log chunk checksum mismatch")
	}
	if len(data) == 0 {
		return data, 0, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, 0, fmt.Errorf("invalid compressed log chunk: %w", err)
	}
	text, readErr := io.ReadAll(io.LimitReader(reader, maxTextBytes+1))
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || len(text) > maxTextBytes {
		return nil, 0, errors.New("invalid or oversized decompressed log chunk")
	}
	return data, len(text), nil
}

func (s *Service) findRun(ctx context.Context, projectID, runID, infraID string) (string, error) {
	filter := bson.M{"experiment_run_id": runID, "is_removed": false}
	if projectID != "" {
		filter["project_id"] = projectID
	}
	if infraID != "" {
		filter["infra_id"] = infraID
	}
	var run struct {
		ProjectID string `bson:"project_id"`
	}
	err := s.db.Collection("chaosExperimentRuns").FindOne(ctx, filter).Decode(&run)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", errors.New("experiment run not found for project or infrastructure")
	}
	if err != nil {
		return "", err
	}
	return run.ProjectID, nil
}

func (s *Service) Ingest(ctx context.Context, request model.RunLogChunkInput) (*model.RunLogChunkAck, error) {
	if request.InfraID == nil || request.InfraID.InfraID == "" || request.Sequence < 0 || request.ExperimentRunID == "" || request.NodeID == "" || request.PodUID == "" ||
		request.PodName == "" || request.Namespace == "" || request.Container == "" {
		return nil, errors.New("log chunk identity and nonnegative sequence are required")
	}
	if request.Status == model.RunLogCaptureStatusCapturing && request.ContentBase64 == "" {
		return nil, errors.New("empty log chunk requires terminal capture status")
	}
	if request.Status != model.RunLogCaptureStatusCapturing && request.ContentBase64 != "" {
		return nil, errors.New("terminal capture status requires an empty chunk")
	}
	if request.StartedAt != nil {
		if _, err := time.Parse(time.RFC3339Nano, *request.StartedAt); err != nil {
			return nil, errors.New("invalid log chunk start timestamp")
		}
	}
	if request.FinishedAt != nil {
		if _, err := time.Parse(time.RFC3339Nano, *request.FinishedAt); err != nil {
			return nil, errors.New("invalid log chunk finish timestamp")
		}
	}
	compressed, rawBytes, err := decodeChunk(request.ContentBase64, request.Sha256)
	if err != nil {
		return nil, err
	}
	projectID, err := s.findRun(ctx, "", request.ExperimentRunID, request.InfraID.InfraID)
	if err != nil {
		return nil, err
	}
	id := streamID(request.InfraID.InfraID, request)
	expiresAt := time.Now().Add(s.retention)
	streams := s.db.Collection(streamsCollection)
	_, err = streams.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$setOnInsert": streamRecord{
		ID: id, ProjectID: projectID, RunID: request.ExperimentRunID, InfraID: request.InfraID.InfraID,
		NodeID: request.NodeID, PodUID: request.PodUID, PodName: request.PodName, Namespace: request.Namespace,
		Container: request.Container, Source: request.Source, Status: model.RunLogCaptureStatusCapturing,
		ExpiresAt: expiresAt,
	}}, options.Update().SetUpsert(true))
	if err != nil {
		return nil, fmt.Errorf("record run log stream: %w", err)
	}
	var stream streamRecord
	if err := streams.FindOne(ctx, bson.M{"_id": id}).Decode(&stream); err != nil {
		return nil, err
	}
	if stream.TerminalSequence != nil && (request.Status == model.RunLogCaptureStatusCapturing || *stream.TerminalSequence != request.Sequence) {
		return nil, errors.New("log stream already closed")
	}
	if len(compressed) > 0 {
		if stream.TerminalSequence != nil && request.Sequence >= *stream.TerminalSequence {
			return nil, errors.New("log chunk follows terminal sequence")
		}
		if err := s.storeChunk(ctx, id, request, compressed, rawBytes, expiresAt); err != nil {
			return nil, err
		}
	}
	if request.Status != model.RunLogCaptureStatusCapturing {
		if request.Status == model.RunLogCaptureStatusComplete {
			// COMPLETE requires a contiguous prefix. PARTIAL can report missing data.
			count, err := s.db.Collection(chunksCollection).CountDocuments(ctx, bson.M{"stream_id": id, "sequence": bson.M{"$lt": request.Sequence}})
			if err != nil {
				return nil, err
			}
			if count != int64(request.Sequence) {
				return nil, errors.New("log stream has a missing chunk before terminal sequence")
			}
			allCount, err := s.db.Collection(chunksCollection).CountDocuments(ctx, bson.M{"stream_id": id})
			if err != nil {
				return nil, err
			}
			if allCount != count {
				return nil, errors.New("log stream has a chunk after terminal sequence")
			}
		}
		status := request.Status
		if stream.Status == model.RunLogCaptureStatusPartial {
			status = model.RunLogCaptureStatusPartial
		}
		_, err = streams.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"status": status, "terminal_sequence": request.Sequence}})
		if err != nil {
			return nil, err
		}
	}
	return &model.RunLogChunkAck{StreamID: id, Sequence: request.Sequence, Accepted: true}, nil
}

func (s *Service) storeChunk(ctx context.Context, id string, request model.RunLogChunkInput, compressed []byte, rawBytes int, expiresAt time.Time) error {
	chunks := s.db.Collection(chunksCollection)
	chunkID := fmt.Sprintf("%s:%d", id, request.Sequence)
	var existing chunkRecord
	err := chunks.FindOne(ctx, bson.M{"_id": chunkID}).Decode(&existing)
	if err == nil {
		if existing.SHA256 != request.Sha256 {
			return errors.New("log chunk sequence has different content")
		}
		return nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return err
	}
	key := fmt.Sprintf("runs/%s/%s/%010d-%s.gz", id[:2], id, request.Sequence, request.Sha256)
	if _, err := s.objects.PutObject(ctx, s.bucket, key, bytes.NewReader(compressed), int64(len(compressed)), minio.PutObjectOptions{ContentType: "application/gzip"}); err != nil {
		return fmt.Errorf("store run log object: %w", err)
	}
	record := chunkRecord{ID: chunkID, StreamID: id, Sequence: request.Sequence, ObjectKey: key,
		SHA256: request.Sha256, RawBytes: rawBytes, StartedAt: request.StartedAt, FinishedAt: request.FinishedAt, ExpiresAt: expiresAt}
	if _, err := chunks.InsertOne(ctx, record); err != nil {
		if !mongo.IsDuplicateKeyError(err) {
			return fmt.Errorf("record run log chunk: %w", err)
		}
		if err := chunks.FindOne(ctx, bson.M{"_id": chunkID}).Decode(&existing); err != nil || existing.SHA256 != request.Sha256 {
			return errors.New("log chunk sequence has different content")
		}
	}
	return nil
}

func encodeCursor(streamID string, sequence int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%d", streamID, sequence)))
}

func decodeCursor(cursor, streamID string) (int, error) {
	if cursor == "" {
		return -1, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(decoded) > 100 {
		return 0, errors.New("invalid log cursor")
	}
	parts := strings.Split(string(decoded), ":")
	if len(parts) != 2 || parts[0] != streamID {
		return 0, errors.New("log cursor does not match selected stream")
	}
	sequence, err := strconv.Atoi(parts[1])
	if err != nil || sequence < 0 {
		return 0, errors.New("invalid log cursor sequence")
	}
	return sequence, nil
}

func (s *Service) Page(ctx context.Context, projectID, runID, nodeID string, selectedStreamID, after *string, first *int) (*model.ExperimentRunLogPage, error) {
	if projectID == "" || runID == "" || nodeID == "" {
		return nil, errors.New("project, experiment run, and node are required")
	}
	if _, err := s.findRun(ctx, projectID, runID, ""); err != nil {
		return nil, err
	}
	pageSize := defaultPageSize
	if first != nil {
		pageSize = *first
	}
	if pageSize < 1 || pageSize > maxPageSize {
		return nil, fmt.Errorf("first must be between 1 and %d", maxPageSize)
	}
	filter := bson.M{"project_id": projectID, "run_id": runID, "node_id": nodeID}
	cursor, err := s.db.Collection(streamsCollection).Find(ctx, filter,
		options.Find().SetSort(bson.D{{Key: "source", Value: 1}, {Key: "pod_name", Value: 1}, {Key: "container", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(2*maxStreamsPerNode + 1))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var records []streamRecord
	if err := cursor.All(ctx, &records); err != nil {
		return nil, err
	}
	records = visibleStreams(records)
	if len(records) > maxStreamsPerNode {
		return nil, errors.New("run node has more than 256 log streams")
	}
	sort.SliceStable(records, func(i, j int) bool {
		return sourceOrder(records[i].Source) < sourceOrder(records[j].Source)
	})
	page := &model.ExperimentRunLogPage{Streams: []*model.RunLogStream{}, Chunks: []*model.RunLogChunk{}, Archived: len(records) > 0}
	if len(records) == 0 {
		return page, nil
	}
	chosen := records[0]
	if selectedStreamID != nil {
		found := false
		for _, record := range records {
			if record.ID == *selectedStreamID {
				chosen, found = record, true
				break
			}
		}
		if !found {
			return nil, errors.New("log stream does not belong to selected run node")
		}
	}
	for _, record := range records {
		page.Streams = append(page.Streams, &model.RunLogStream{StreamID: record.ID, Source: record.Source,
			PodName: record.PodName, Namespace: record.Namespace, Container: record.Container, Status: record.Status})
	}
	previous := -1
	if after != nil {
		previous, err = decodeCursor(*after, chosen.ID)
		if err != nil {
			return nil, err
		}
	}
	chunkCursor, err := s.db.Collection(chunksCollection).Find(ctx,
		bson.M{"stream_id": chosen.ID, "sequence": bson.M{"$gt": previous}},
		options.Find().SetSort(bson.D{{Key: "sequence", Value: 1}}).SetLimit(int64(pageSize+1)))
	if err != nil {
		return nil, err
	}
	defer chunkCursor.Close(ctx)
	var chunks []chunkRecord
	if err := chunkCursor.All(ctx, &chunks); err != nil {
		return nil, err
	}
	expected := previous + 1
	pageBytes := 0
	for _, chunk := range chunks {
		if chunk.Sequence != expected && chosen.Status == model.RunLogCaptureStatusPartial {
			expected = chunk.Sequence
		}
		if chunk.Sequence != expected || len(page.Chunks) == pageSize || pageBytes+chunk.RawBytes > maxTextBytes {
			break
		}
		text, err := s.readChunk(ctx, chunk)
		if err != nil {
			return nil, err
		}
		page.Chunks = append(page.Chunks, &model.RunLogChunk{Sequence: chunk.Sequence, Text: text,
			StartedAt: chunk.StartedAt, FinishedAt: chunk.FinishedAt})
		pageBytes += chunk.RawBytes
		expected++
		encoded := encodeCursor(chosen.ID, chunk.Sequence)
		page.NextCursor = &encoded
	}
	page.HasMore = len(chunks) > len(page.Chunks)
	return page, nil
}

// Pod GC can remove an Argo pod before a later informer resync. The collector
// then records an empty, synthetic PARTIAL stream for the missing pod. Keep
// that warning when it is the only evidence of capture, but hide it when a
// concrete container stream for the same pod was already archived.
func visibleStreams(records []streamRecord) []streamRecord {
	type podKey struct {
		source    model.RunLogSource
		podName   string
		namespace string
	}
	concrete := make(map[podKey]bool, len(records))
	for _, record := range records {
		if record.PodUID != record.PodName || record.Container != "unknown" {
			concrete[podKey{record.Source, record.PodName, record.Namespace}] = true
		}
	}
	visible := records[:0]
	for _, record := range records {
		key := podKey{record.Source, record.PodName, record.Namespace}
		if record.PodUID == record.PodName && record.Container == "unknown" &&
			record.Status == model.RunLogCaptureStatusPartial && concrete[key] {
			continue
		}
		visible = append(visible, record)
	}
	return visible
}

func sourceOrder(source model.RunLogSource) int {
	switch source {
	case model.RunLogSourceWorkflow:
		return 0
	case model.RunLogSourceExperiment:
		return 1
	default:
		return 2
	}
}

func (s *Service) readChunk(ctx context.Context, chunk chunkRecord) (string, error) {
	object, err := s.objects.GetObject(ctx, s.bucket, chunk.ObjectKey, minio.GetObjectOptions{})
	if err != nil {
		return "", fmt.Errorf("read run log object: %w", err)
	}
	defer object.Close()
	compressed, err := io.ReadAll(io.LimitReader(object, maxCompressedBytes+1))
	if err != nil || len(compressed) > maxCompressedBytes {
		return "", errors.New("stored log chunk is unreadable or oversized")
	}
	hash := sha256.Sum256(compressed)
	if hex.EncodeToString(hash[:]) != chunk.SHA256 {
		return "", errors.New("stored log chunk checksum mismatch")
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return "", err
	}
	text, err := io.ReadAll(io.LimitReader(reader, maxTextBytes+1))
	closeErr := reader.Close()
	if err != nil || closeErr != nil || len(text) != chunk.RawBytes || len(text) > maxTextBytes {
		return "", errors.New("stored log chunk decompression failed")
	}
	return strings.ToValidUTF8(string(text), "�"), nil
}

// DeleteRun reclaims quota after a run is soft-deleted. Bucket lifecycle remains
// the recovery path if the process stops during this best-effort cleanup.
func (s *Service) DeleteRun(ctx context.Context, projectID, runID string) error {
	streams, err := s.db.Collection(streamsCollection).Find(ctx, bson.M{"project_id": projectID, "run_id": runID})
	if err != nil {
		return err
	}
	var records []streamRecord
	if err := streams.All(ctx, &records); err != nil {
		return err
	}
	for _, stream := range records {
		chunks, err := s.db.Collection(chunksCollection).Find(ctx, bson.M{"stream_id": stream.ID})
		if err != nil {
			return err
		}
		for chunks.Next(ctx) {
			var chunk chunkRecord
			if err := chunks.Decode(&chunk); err != nil {
				chunks.Close(ctx)
				return err
			}
			if err := s.objects.RemoveObject(ctx, s.bucket, chunk.ObjectKey, minio.RemoveObjectOptions{}); err != nil {
				chunks.Close(ctx)
				return fmt.Errorf("remove run log object: %w", err)
			}
		}
		if err := chunks.Err(); err != nil {
			chunks.Close(ctx)
			return err
		}
		chunks.Close(ctx)
		if _, err := s.db.Collection(chunksCollection).DeleteMany(ctx, bson.M{"stream_id": stream.ID}); err != nil {
			return err
		}
	}
	_, err = s.db.Collection(streamsCollection).DeleteMany(ctx, bson.M{"project_id": projectID, "run_id": runID})
	return err
}
