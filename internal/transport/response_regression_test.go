package transport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpstreamRPCDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/destination" {
			redirected.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/destination", http.StatusTemporaryRedirect)
	}))
	defer upstream.Close()
	manager := NewManager()
	t.Cleanup(manager.CloseIdleConnections)
	opts := RequestOptions{URL: upstream.URL + "/rpc", Body: []byte("fixture"), Timeout: time.Second}
	buffered, err := manager.Do(t.Context(), opts)
	if err != nil || buffered.Status != http.StatusTemporaryRedirect {
		t.Fatalf("buffered response = %#v, err=%v", buffered, err)
	}
	stream, err := manager.DoStream(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusTemporaryRedirect || redirected.Load() != 0 {
		t.Fatalf("redirect was followed: stream status=%d, destination requests=%d", stream.StatusCode, redirected.Load())
	}
	if !slices.Equal(buffered.SentHeaders, SnapshotHeaders(stream.Request.Header)) {
		t.Fatal("buffered and streaming requests differ")
	}
}

func TestResponseCaptureDistinguishesExactAndTruncatedBodies(t *testing.T) {
	const limit = 8
	for _, tt := range []struct {
		name      string
		status    int
		body      string
		length    string
		complete  bool
		oversized bool
	}{
		{"chunked error exactly at limit", 429, "12345678", "", true, false},
		{"chunked error beyond limit", 429, "123456789", "", false, false},
		{"interrupted error body retains status", 429, "quota", "30", false, false},
		{"successful body exactly at limit", 200, "12345678", "", true, false},
		{"successful body beyond limit", 200, "123456789", "", false, true},
		{"advertised success beyond limit", 200, "123456789", "9", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.length != "" {
					w.Header().Set("Content-Length", tt.length)
				}
				w.WriteHeader(tt.status)
				_ = http.NewResponseController(w).Flush()
				_, _ = fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			manager := NewManager()
			t.Cleanup(manager.CloseIdleConnections)
			resp, err := manager.Do(context.Background(), RequestOptions{URL: server.URL, MaxBytes: limit, Timeout: time.Second})
			if tt.oversized {
				if !errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("expected response size error, got %v", err)
				}
				return
			}
			if err != nil || resp.Status != tt.status || resp.BodyComplete != tt.complete ||
				string(resp.Body) != tt.body[:min(len(tt.body), limit)] {
				t.Fatalf("response = %#v, err=%v", resp, err)
			}
		})
	}
}
