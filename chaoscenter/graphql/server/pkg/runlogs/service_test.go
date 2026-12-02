package runlogs

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/graph/model"
)

func encodedChunk(t *testing.T, text string) (string, string) {
	t.Helper()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(compressed.Bytes())
	return base64.StdEncoding.EncodeToString(compressed.Bytes()), hex.EncodeToString(hash[:])
}

func TestDecodeChunkBoundsAndIntegrity(t *testing.T) {
	encoded, checksum := encodedChunk(t, "first line\nsecond line\n")
	_, rawBytes, err := decodeChunk(encoded, checksum)
	if err != nil || rawBytes != len("first line\nsecond line\n") {
		t.Fatalf("valid chunk: bytes=%d err=%v", rawBytes, err)
	}
	if _, _, err := decodeChunk(encoded, strings.Repeat("0", 64)); err == nil {
		t.Fatal("checksum mismatch accepted")
	}
	if _, _, err := decodeChunk(encoded, checksum[:63]); err == nil {
		t.Fatal("short checksum accepted")
	}
	large, largeHash := encodedChunk(t, strings.Repeat("x", maxTextBytes+1))
	if _, _, err := decodeChunk(large, largeHash); err == nil {
		t.Fatal("decompression bomb accepted")
	}
	if _, _, err := decodeChunk(strings.Repeat("A", base64.StdEncoding.EncodedLen(maxCompressedBytes)+1), checksum); err == nil {
		t.Fatal("oversized encoded chunk accepted")
	}
	emptyHash := sha256.Sum256(nil)
	if _, rawBytes, err := decodeChunk("", hex.EncodeToString(emptyHash[:])); err != nil || rawBytes != 0 {
		t.Fatalf("empty terminal chunk: bytes=%d err=%v", rawBytes, err)
	}
}

func TestCursorScopedToStream(t *testing.T) {
	cursor := encodeCursor("stream-a", 42)
	sequence, err := decodeCursor(cursor, "stream-a")
	if err != nil || sequence != 42 {
		t.Fatalf("decode cursor: sequence=%d err=%v", sequence, err)
	}
	if _, err := decodeCursor(cursor, "stream-b"); err == nil {
		t.Fatal("cursor accepted for another stream")
	}
	if _, err := decodeCursor("not-base64!", "stream-a"); err == nil {
		t.Fatal("invalid cursor accepted")
	}
}

func TestStreamIDUsesPodIdentity(t *testing.T) {
	request := model.RunLogChunkInput{ExperimentRunID: "run", NodeID: "node", PodUID: "pod-1", PodName: "pod", Namespace: "ns", Container: "main", Source: model.RunLogSourceWorkflow}
	first := streamID("infra", request)
	if first != streamID("infra", request) {
		t.Fatal("same pod identity produced different stream IDs")
	}
	request.PodUID = "pod-2"
	if first == streamID("infra", request) {
		t.Fatal("different pod UID reused stream ID")
	}
}

func TestVisibleStreamsHidesOnlySupersededMissingPod(t *testing.T) {
	missing := streamRecord{ID: "missing", PodUID: "pod-a", PodName: "pod-a", Namespace: "litmus", Container: "unknown", Source: model.RunLogSourceWorkflow, Status: model.RunLogCaptureStatusPartial}
	actual := streamRecord{ID: "actual", PodUID: "uid-a", PodName: "pod-a", Namespace: "litmus", Container: "main", Source: model.RunLogSourceWorkflow, Status: model.RunLogCaptureStatusComplete}
	other := streamRecord{ID: "other", PodUID: "pod-b", PodName: "pod-b", Namespace: "litmus", Container: "unknown", Source: model.RunLogSourceWorkflow, Status: model.RunLogCaptureStatusPartial}
	visible := visibleStreams([]streamRecord{missing, actual, other})
	if len(visible) != 2 || visible[0].ID != "actual" || visible[1].ID != "other" {
		t.Fatalf("unexpected visible streams: %+v", visible)
	}
}
