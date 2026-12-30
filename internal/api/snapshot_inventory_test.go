package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"aistudioapi/internal/upstreamdump"
)

func TestSnapshotInventoryHTTP(t *testing.T) {
	s, dir := newTestServer(t, "fixture-pass")
	h := s.Handler()
	get := func(t *testing.T, ctx context.Context, token string, status int, want map[string]any) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/requests/upstream-snapshots", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("inventory: HTTP %d, want %d; %s", w.Code, status, w.Body)
		}
		if want == nil {
			if w.Body.Len() != 0 {
				t.Fatalf("canceled inventory sent a response: %s", w.Body)
			}
			return
		}
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("inventory: got %v, want %v, err %v", got, want, err)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("inventory should not be cached")
		}
	}
	bg := context.Background()
	inventory := func(ok, bad, size float64) map[string]any {
		return map[string]any{"success": ok, "error": bad, "bytes": size, "keep": float64(5)}
	}
	failure := map[string]any{"detail": "无法读取快照库存"}

	upstreamdump.SetDir("")
	get(t, bg, "fixture-pass", 200, inventory(0, 0, 0))
	snapshotDir := filepath.Join(dir, "snapshot-fixture")
	if err := os.WriteFile(snapshotDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	upstreamdump.SetDir(snapshotDir)
	get(t, bg, "fixture-pass", 500, failure)
	if err := os.Remove(snapshotDir); err != nil {
		t.Fatal(err)
	}
	get(t, bg, "fixture-pass", 500, failure)
	if err := os.Mkdir(snapshotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	get(t, bg, "fixture-pass", 200, inventory(0, 0, 0))
	if err := os.WriteFile(filepath.Join(snapshotDir, "req_success.upstream.ok.json"), []byte("success"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapshotDir, "req_error.upstream.json"), []byte("error"), 0o600); err != nil {
		t.Fatal(err)
	}
	get(t, bg, "fixture-pass", 200, inventory(1, 1, 12))
	t.Run("dangling link", func(t *testing.T) {
		link := filepath.Join(snapshotDir, "req_broken.upstream.json")
		if err := os.Symlink("missing", link); err != nil {
			t.Skipf("symlinks are not available: %v", err)
		}
		get(t, bg, "fixture-pass", 500, failure)
		if err := os.WriteFile(filepath.Join(snapshotDir, "missing"), []byte("target"), 0o600); err != nil {
			t.Fatal(err)
		}
		get(t, bg, "fixture-pass", 200, inventory(1, 2, 18))
	})

	canceled, cancel := context.WithCancel(bg)
	cancel()
	get(t, canceled, "fixture-pass", 200, nil) // the recorder defaults to 200 if nothing is written
	expired, cancel := context.WithDeadline(bg, time.Unix(0, 0))
	defer cancel()
	get(t, expired, "fixture-pass", 504, map[string]any{"detail": "读取快照库存超时"})
	req := httptest.NewRequest(http.MethodGet, "/api/requests/upstream-snapshots", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("inventory accessed without credentials: HTTP %d", w.Code)
	}
	s.StartShutdown()
	get(t, bg, "fixture-pass", 503, map[string]any{"detail": "服务正在关闭"})
}

func TestSnapshotClearScope(t *testing.T) {
	s, _ := newTestServer(t, "fixture-pass")
	h := s.Handler()
	for _, tc := range []struct {
		query             string
		status, remaining int
	}{
		{"", 200, 0}, {"?scope=all", 200, 0}, {"?scope=success", 200, 1},
		{"?s%63ope=succe%73s", 200, 1}, {"?scope=other", 400, 2},
		{"?scope=success%ZZ", 400, 2}, {"?scope=all;scope=success", 400, 2},
		{"?scope=", 400, 2}, {"?scope=all&scope=success", 400, 2},
		{"?scope=success&scope=success", 400, 2},
		{"?scpoe=success", 400, 2}, {"?Scope=success", 400, 2},
		{"?%FFscope=success", 400, 2}, {"?scope=success&other=1", 400, 2},
	} {
		t.Run(tc.query, func(t *testing.T) {
			dir := t.TempDir()
			upstreamdump.SetDir(dir)
			for _, name := range []string{"req_success.upstream.ok.json", "req_error.upstream.json"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			req := httptest.NewRequest(http.MethodDelete, "/api/requests/upstream-snapshots"+tc.query, nil)
			req.Header.Set("Authorization", "Bearer fixture-pass")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			files, err := os.ReadDir(dir)
			if err != nil || w.Code != tc.status || len(files) != tc.remaining ||
				(tc.remaining == 1 && files[0].Name() != "req_error.upstream.json") {
				t.Fatalf("HTTP %d, remaining files %v (err %v); want HTTP %d and %d files", w.Code, files, err, tc.status, tc.remaining)
			}
		})
	}
}
