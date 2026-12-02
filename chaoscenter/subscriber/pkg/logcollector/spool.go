package logcollector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxChunkBytes        = 64 << 10
	defaultSpoolMaxBytes = 1 << 30
	staleTempAge         = time.Hour
)

type streamKey struct {
	RunID     string
	NodeID    string
	PodUID    string
	PodName   string
	Namespace string
	Container string
	Source    string
}

func (k streamKey) directory() string {
	sum := sha256.Sum256([]byte(strings.Join([]string{k.RunID, k.NodeID, k.PodUID, k.PodName, k.Namespace, k.Container, k.Source}, "\x00")))
	return hex.EncodeToString(sum[:])
}

type cursor struct {
	NextSequence   int    `json:"nextSequence"`
	LastTimestamp  string `json:"lastTimestamp,omitempty"`
	TimestampCount int    `json:"timestampCount,omitempty"`
	LineOffset     int    `json:"lineOffset,omitempty"`
	Status         string `json:"status,omitempty"`
}

// Cursor files carry the stream identity so a collector can safely retire
// them after their Kubernetes owner has disappeared. Older files without a
// key remain readable and are conservatively retained.
type cursorRecord struct {
	cursor
	Key streamKey `json:"key"`
}

type staleCursor struct {
	Key   streamKey
	State cursor
}

type logChunk struct {
	Key           streamKey `json:"key"`
	Sequence      int       `json:"sequence"`
	ContentBase64 string    `json:"contentBase64"`
	SHA256        string    `json:"sha256"`
	StartedAt     string    `json:"startedAt,omitempty"`
	FinishedAt    string    `json:"finishedAt,omitempty"`
	Status        string    `json:"status"`
	Cursor        cursor    `json:"cursor"`
}

type spool struct {
	dir      string
	maxBytes int64
	mu       sync.Mutex
	writeMu  sync.Mutex
	bytes    int64
}

func newSpool(dir string, maxBytes int64) (*spool, error) {
	if dir == "" || maxBytes < maxChunkBytes {
		return nil, errors.New("invalid log spool configuration")
	}
	if err := os.MkdirAll(filepath.Join(dir, "pending"), 0700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "cursors"), 0700); err != nil {
		return nil, err
	}
	s := &spool{dir: dir, maxBytes: maxBytes}
	err := filepath.WalkDir(filepath.Join(dir, "pending"), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(path) != ".json" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		s.bytes += info.Size()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *spool) cursorPath(key streamKey) string {
	return filepath.Join(s.dir, "cursors", key.directory()+".json")
}

func (s *spool) pendingPath(key streamKey, sequence int) string {
	return filepath.Join(s.dir, "pending", key.directory(), fmt.Sprintf("%012d.json", sequence))
}

func (s *spool) loadCursor(key streamKey) (cursor, error) {
	var state cursor
	data, err := os.ReadFile(s.cursorPath(key))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return state, err
	}
	if err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			return state, err
		}
	}
	files, err := os.ReadDir(filepath.Join(s.dir, "pending", key.directory()))
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	for _, file := range files {
		if file.IsDir() || filepath.Ext(file.Name()) != ".json" {
			continue
		}
		sequence, err := strconv.Atoi(file.Name()[:len(file.Name())-5])
		if err != nil || sequence < state.NextSequence {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, "pending", key.directory(), file.Name()))
		if err != nil {
			return state, err
		}
		var pending logChunk
		if err := json.Unmarshal(data, &pending); err != nil {
			return state, err
		}
		state = pending.Cursor
	}
	return state, nil
}

func (s *spool) enqueue(ctx context.Context, chunk logChunk) error {
	data, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	if len(data) > maxChunkBytes*2+4096 {
		return fmt.Errorf("log chunk exceeds spool record limit: %d bytes", len(data))
	}
	path := s.pendingPath(chunk.Key, chunk.Sequence)
	if existing, err := os.ReadFile(path); err == nil {
		if !bytes.Equal(existing, data) {
			return errors.New("conflicting queued log chunk sequence")
		}
		state, err := json.Marshal(cursorRecord{cursor: chunk.Cursor, Key: chunk.Key})
		if err != nil {
			return err
		}
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		return writeAtomic(s.cursorPath(chunk.Key), state)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for {
		s.mu.Lock()
		if chunk.ContentBase64 == "" || s.bytes+int64(len(data)) <= s.maxBytes {
			s.bytes += int64(len(data))
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if existing, err := os.ReadFile(path); err == nil {
		s.release(int64(len(data)))
		if !bytes.Equal(existing, data) {
			return errors.New("conflicting queued log chunk sequence")
		}
		state, err := json.Marshal(cursorRecord{cursor: chunk.Cursor, Key: chunk.Key})
		if err != nil {
			return err
		}
		return writeAtomic(s.cursorPath(chunk.Key), state)
	} else if !errors.Is(err, os.ErrNotExist) {
		s.release(int64(len(data)))
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		s.release(int64(len(data)))
		return err
	}
	if err := writeAtomic(path, data); err != nil {
		s.release(int64(len(data)))
		return err
	}
	state, err := json.Marshal(cursorRecord{cursor: chunk.Cursor, Key: chunk.Key})
	if err != nil {
		return err
	}
	return writeAtomic(s.cursorPath(chunk.Key), state)
}

func (s *spool) release(size int64) {
	s.mu.Lock()
	s.bytes -= size
	s.mu.Unlock()
}

func writeAtomic(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err == nil {
		defer dir.Close()
		return dir.Sync()
	}
	return err
}

// pruneStale never discards unacknowledged chunks or cursors for sources still
// visible to the informers. Nonterminal cursors are returned to be marked
// PARTIAL by the collector before they can be removed on a later pass.
func (s *spool) pruneStale(cutoff time.Time, protected map[string]struct{}) ([]staleCursor, error) {
	files, err := os.ReadDir(filepath.Join(s.dir, "cursors"))
	if err != nil {
		return nil, err
	}
	var abandoned []staleCursor
	for _, file := range files {
		if file.IsDir() || filepath.Ext(file.Name()) != ".json" {
			continue
		}
		path := filepath.Join(s.dir, "cursors", file.Name())
		s.writeMu.Lock()
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			s.writeMu.Unlock()
			continue
		}
		if err != nil {
			s.writeMu.Unlock()
			return abandoned, err
		}
		if !info.ModTime().Before(cutoff) {
			s.writeMu.Unlock()
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			s.writeMu.Unlock()
			return abandoned, err
		}
		var record cursorRecord
		if err := json.Unmarshal(data, &record); err != nil {
			s.writeMu.Unlock()
			return abandoned, fmt.Errorf("decode log cursor %s: %w", path, err)
		}
		// The filename check also keeps legacy cursors, which lack a key.
		if record.Key.RunID == "" || record.Key.directory()+".json" != file.Name() {
			s.writeMu.Unlock()
			continue
		}
		owner := podSource{RunID: record.Key.RunID, NodeID: record.Key.NodeID,
			PodName: record.Key.PodName, Namespace: record.Key.Namespace, Source: record.Key.Source}
		if _, ok := protected[owner.id()]; ok {
			s.writeMu.Unlock()
			continue
		}
		pending, err := os.ReadDir(filepath.Join(s.dir, "pending", record.Key.directory()))
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		} else if err != nil {
			s.writeMu.Unlock()
			return abandoned, err
		}
		if len(pending) != 0 {
			s.writeMu.Unlock()
			continue
		}
		if record.Status == "COMPLETE" || record.Status == "PARTIAL" {
			err = os.Remove(path)
		} else {
			abandoned = append(abandoned, staleCursor{Key: record.Key, State: record.cursor})
		}
		s.writeMu.Unlock()
		if err != nil {
			return abandoned, err
		}
	}
	return abandoned, nil
}

// Called with writeMu held, so no local writer can create a chunk while its
// directory is being removed. Old interrupted atomic writes are safe to drop.
func (s *spool) removeEmptyPendingDir(path string) error {
	files, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, file := range files {
		if file.IsDir() || !strings.HasPrefix(file.Name(), ".pending-") {
			return nil
		}
		info, err := file.Info()
		if err != nil {
			return err
		}
		if time.Since(info.ModTime()) < staleTempAge {
			return nil
		}
		if err := os.Remove(filepath.Join(path, file.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *spool) uploadOnce(ctx context.Context, endpoint string, identity map[string]string, client *http.Client) (bool, error) {
	directories, err := os.ReadDir(filepath.Join(s.dir, "pending"))
	if err != nil {
		return false, err
	}
	var uploaded bool
	var firstErr error
	for _, directory := range directories {
		if !directory.IsDir() {
			continue
		}
		path := filepath.Join(s.dir, "pending", directory.Name())
		files, err := os.ReadDir(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return uploaded, err
		}
		for _, file := range files {
			if file.IsDir() || filepath.Ext(file.Name()) != ".json" {
				continue
			}
			name := filepath.Join(path, file.Name())
			s.writeMu.Lock()
			data, err := os.ReadFile(name)
			s.writeMu.Unlock()
			if err != nil {
				return uploaded, err
			}
			var chunk logChunk
			if err := json.Unmarshal(data, &chunk); err != nil {
				return uploaded, fmt.Errorf("read queued log chunk %s: %w", name, err)
			}
			if err := sendChunk(ctx, endpoint, identity, client, chunk); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				break
			}
			s.writeMu.Lock()
			err = os.Remove(name)
			if err == nil {
				err = s.removeEmptyPendingDir(path)
			}
			s.writeMu.Unlock()
			if err != nil {
				return uploaded, err
			}
			s.release(int64(len(data)))
			uploaded = true
			break // Keep sequence order within this stream.
		}
		s.writeMu.Lock()
		err = s.removeEmptyPendingDir(path)
		s.writeMu.Unlock()
		if err != nil {
			return uploaded, err
		}
	}
	return uploaded, firstErr
}

const ingestMutation = `mutation IngestRunLogChunk($request: RunLogChunkInput!) { ingestRunLogChunk(request: $request) { streamID sequence accepted } }`

func sendChunk(ctx context.Context, endpoint string, identity map[string]string, client *http.Client, chunk logChunk) error {
	input := map[string]interface{}{
		"infraID": map[string]string{
			"infraID": identity["INFRA_ID"], "accessKey": identity["ACCESS_KEY"], "version": identity["VERSION"],
		},
		"experimentRunID": chunk.Key.RunID,
		"nodeID":          chunk.Key.NodeID,
		"podUID":          chunk.Key.PodUID,
		"podName":         chunk.Key.PodName,
		"namespace":       chunk.Key.Namespace,
		"container":       chunk.Key.Container,
		"source":          chunk.Key.Source,
		"sequence":        chunk.Sequence,
		"contentBase64":   chunk.ContentBase64,
		"sha256":          chunk.SHA256,
		"status":          chunk.Status,
	}
	if chunk.StartedAt != "" {
		input["startedAt"] = chunk.StartedAt
	}
	if chunk.FinishedAt != "" {
		input["finishedAt"] = chunk.FinishedAt
	}
	requestBody, err := json.Marshal(map[string]interface{}{"query": ingestMutation, "variables": map[string]interface{}{"request": input}})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(requestBody))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("log ingestion HTTP %d", response.StatusCode)
	}
	var result struct {
		Data struct {
			Ack struct {
				Sequence int  `json:"sequence"`
				Accepted bool `json:"accepted"`
			} `json:"ingestRunLogChunk"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	limited := io.LimitReader(response.Body, 32<<10)
	if err := json.NewDecoder(limited).Decode(&result); err != nil {
		return err
	}
	if len(result.Errors) > 0 {
		return fmt.Errorf("log ingestion GraphQL error: %s", result.Errors[0].Message)
	}
	if !result.Data.Ack.Accepted || result.Data.Ack.Sequence != chunk.Sequence {
		return errors.New("log ingestion did not acknowledge chunk")
	}
	return nil
}

func encodeContent(data []byte) (string, string) {
	sum := sha256.Sum256(data)
	return base64.StdEncoding.EncodeToString(data), hex.EncodeToString(sum[:])
}
