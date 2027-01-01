package internal

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func parseRangeHeader(h string, total int64) (int64, int64, bool) {
	if !strings.HasPrefix(h, "bytes=") {
		return 0, total - 1, false
	}
	parts := strings.SplitN(strings.TrimPrefix(h, "bytes="), "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	start, err1 := strconv.ParseInt(parts[0], 10, 64)
	end, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end >= total || start > end {
		return 0, 0, false
	}
	return start, end, true
}

func TestDownloadRetriesTruncatedChunkAndPreservesIntegrity(t *testing.T) {
	payload := make([]byte, 32*1024)
	for i := range payload {
		payload[i] = byte((i*31 + 7) % 251)
	}

	var firstChunkTruncated atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		start, end, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(payload)))
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		chunk := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)

		// Truncate the first range request mid-body once to simulate CDN EOF.
		if start == 0 && firstChunkTruncated.CompareAndSwap(false, true) {
			_, _ = w.Write(chunk[:len(chunk)/2])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			hj, ok := w.(http.Hijacker)
			if ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			return
		}
		_, _ = w.Write(chunk)
	}))
	defer srv.Close()

	GlobalConfig = &Config{}
	dm := NewDownloaderManager()
	dm.concurrency = 4
	outPath := filepath.Join(t.TempDir(), "video.mp4.1")
	if err := dm.download(DownloadUrls{Url: srv.URL + "/video.m4s"}, outPath); err != nil {
		t.Fatalf("download() failed on transient chunk truncation: %v", err)
	}

	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("downloaded file is corrupted (len=%d, want=%d)", len(got), len(payload))
	}
}

func TestDownloadReturnsErrorOnPersistentTruncatedChunk(t *testing.T) {
	payload := bytes.Repeat([]byte{0xAB}, 16*1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		start, end, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(payload)))
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		chunk := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		// Always return half the chunk so Content-Length is never satisfied.
		_, _ = w.Write(chunk[:len(chunk)/2])
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer srv.Close()

	GlobalConfig = &Config{}
	dm := NewDownloaderManager()
	dm.concurrency = 2
	outPath := filepath.Join(t.TempDir(), "corrupt.mp4.1")
	if err := dm.download(DownloadUrls{Url: srv.URL + "/video.m4s"}, outPath); err == nil {
		t.Fatal("expected download() to fail when chunks are persistently truncated, got nil")
	}
}
