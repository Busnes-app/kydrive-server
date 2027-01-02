package vaultmobile

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidName(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"a", "hello.txt", "Photo 2027-01-02.jpg", "日本語.md"} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a\x00b", strings.Repeat("x", 256)} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true, want false", bad)
		}
	}
}

type chunkMockHost struct {
	received  []byte
	conflict  bool
	resynced  bool
	putChunks int
}

func (m *chunkMockHost) Do(method, path string, headers, body []byte, _ int64) (*Answer, error) {
	switch {
	case method == "PUT" && strings.HasPrefix(path, "/api/vault-uploads/"):
		m.putChunks++
		if !m.conflict && m.putChunks == 2 {
			// Simulate a chunk offset mismatch so uploadTempChunks queries GET status and resumes.
			m.conflict = true
			return &Answer{Status: http.StatusConflict, Body: []byte(`{"error":"offset"}`)}, nil
		}
		var h map[string]string
		if err := json.Unmarshal(headers, &h); err != nil {
			return nil, err
		}
		if h["Content-Type"] != "application/octet-stream" || !strings.HasPrefix(h["Content-Range"], "bytes ") {
			return &Answer{Status: http.StatusBadRequest, Body: []byte(`{"error":"bad headers"}`)}, nil
		}
		m.received = append(m.received, body...)
		return &Answer{Status: http.StatusNoContent}, nil
	case method == "GET" && strings.HasPrefix(path, "/api/vault-uploads/"):
		m.resynced = true
		data, _ := json.Marshal(map[string]int64{"received": int64(len(m.received))})
		return &Answer{Status: http.StatusOK, Body: data}, nil
	default:
		return &Answer{Status: http.StatusNotFound}, nil
	}
}

func (m *chunkMockHost) Sign([]byte) ([]byte, error) { return nil, errors.New("unused") }
func (m *chunkMockHost) PublicKey() []byte           { return nil }

func TestUploadTempChunksMultiChunkAndResync(t *testing.T) {
	t.Parallel()
	// > 8 MiB forces two chunks; mock triggers a 409 on the second chunk and verifies GET resync.
	total := int64(uploadChunkBytes + 4096)
	payload := make([]byte, total)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	tmp := filepath.Join(t.TempDir(), "cipher.bin")
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	mock := &chunkMockHost{}
	up := &client{host: mock, sleep: func(time.Duration) {}, closed: func() bool { return false }, now: time.Now, noDeadline: true}
	var last int64
	if err := uploadTempChunks(up, "sid-1", tmp, total, func(sent int64) error {
		if sent < last || sent > total {
			t.Fatalf("bad progress %d (prev %d) / %d", sent, last, total)
		}
		last = sent
		return nil
	}); err != nil {
		t.Fatalf("uploadTempChunks: %v", err)
	}
	if !mock.resynced || mock.putChunks != 3 || last != total {
		t.Fatalf("resynced=%v putChunks=%d last=%d", mock.resynced, mock.putChunks, last)
	}
	if !bytes.Equal(mock.received, payload) {
		t.Fatalf("received %d bytes, want %d with exact content", len(mock.received), len(payload))
	}
}
