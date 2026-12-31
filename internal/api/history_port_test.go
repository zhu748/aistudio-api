package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
)

func TestHistoryManagementContractFromPython(t *testing.T) {
	srv, _ := newTestServer(t, "local-fixture")
	h := srv.Handler()
	now := float64(time.Now().Unix())
	srv.History.Begin(history.Record{RequestID: "req_live", Result: "running", Path: "/example", Method: "POST", StartedAt: now, Events: []history.Event{{Stage: "received"}}})
	for _, row := range []history.Record{{RequestID: "req_short", Result: "success", ElapsedMs: new(10.0), StartedAt: now}, {RequestID: "req_long", Result: "success", ElapsedMs: new(10.75), StartedAt: now, Attempts: []history.Attempt{{}, {}}}} {
		srv.History.Finish(row)
	}
	get := func(path string) (map[string]any, http.Header, int) {
		t.Helper()
		rec := historyV2Request(h, path, "local-fixture")
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("bad response at %s: %v", path, err)
		}
		return resp, rec.Header(), rec.Code
	}
	for _, tc := range []struct {
		path, want, not string
	}{{"/api/requests/active", "method", "attempt_count"}, {"/api/requests/active?summary=true", "attempt_count", "method"}} {
		result, _, code := get(tc.path)
		rows := result["items"].([]any)
		row := rows[0].(map[string]any)
		if code != 200 || row[tc.want] == nil || row[tc.not] != nil {
			t.Fatalf("projection at %s: %+v", tc.path, row)
		}
	}
	for _, tc := range []struct {
		path  string
		count float64
	}{{"/api/requests?min_elapsed_ms=10.5", 1}, {"/api/requests?retried=false", 2}, {"/api/requests?retried=true", 1}} {
		result, _, code := get(tc.path)
		if code != 200 || result["total"] != tc.count || len(result["items"].([]any)) != int(tc.count) {
			t.Fatalf("filter at %s: %+v", tc.path, result)
		}
	}
	result, _, code := get("/api/requests/export")
	if code != 200 || result["total"] != 2.0 || result["page"] != 1.0 || result["page_size"] != 5000.0 || result["truncated"] != false {
		t.Fatalf("export envelope: %+v", result)
	}
	srv.exporting.Store(true)
	_, headers, code := get("/api/requests/export")
	if code != 429 || headers.Get("Retry-After") != "1" || headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("busy export: %d %v", code, headers)
	}
}

func readFixtureLogPage(t *testing.T, h http.Handler, path string) map[string]any {
	t.Helper()
	w := historyV2Request(h, path, "log-fixture")
	var page map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != 200 ||
		w.Result().Header.Get("Cache-Control") != "no-store" || bytes.Contains(w.Body.Bytes(), []byte("logs.jsonl")) {
		t.Fatalf("%s: %d %v %s", path, w.Code, w.Header(), w.Body)
	}
	return page
}

func TestLogRoutesReportRingOccupancyAndDefaultCategory(t *testing.T) {
	srv, _ := newTestServer(t, "log-fixture")
	h := srv.Handler()
	logging.Clear()
	logging.WithContext("WARNING", "requests", "req_hist", "models/unit", "a", "chronology")
	logging.Info("server", "chronology")
	result := readFixtureLogPage(t, h, "/api/logs?model=unit&search=chronology")
	if result["count"] != 1.0 || result["total"].(float64) < 2 {
		t.Fatalf("ring filter/count: %+v", result)
	}
	result = readFixtureLogPage(t, h, "/api/logs/history?search=chronology")
	if result["total"] != 1.0 || result["dropped"] != 0.0 || result["total_truncated"] != false {
		t.Fatalf("archive default: %+v", result)
	}
	if !reflect.DeepEqual(result["logs"], result["items"]) || result["logs"] == nil {
		t.Fatal("missing legacy logs alias")
	}
	delete(result, "logs")
	slim := readFixtureLogPage(t, h, "/api/logs/history?search=chronology&items_only=true")
	if !reflect.DeepEqual(slim, result) {
		t.Fatalf("items_only must omit only the logs alias: %+v", slim)
	}
	result = readFixtureLogPage(t, h, "/api/logs/history?category=all&search=chronology")
	if result["total"] != 2.0 {
		t.Fatalf("all categories: %+v", result)
	}
	for _, route := range []string{"/api/logs", "/api/logs/history"} {
		for level, count := range map[string]float64{"WARN": 1, "fatal": 0} {
			page := readFixtureLogPage(t, h, route+"?category=all&search=chronology&level="+level)
			if page["count"] != count {
				t.Errorf("%s level=%s: count=%v, want %v", route, level, page["count"], count)
			}
		}
	}
}

func TestManagementRouteBoundaries(t *testing.T) {
	srv, _ := newTestServer(t, "local-fixture")
	h := srv.Handler()
	for _, tc := range []struct {
		method, path, allow string
		want                int
	}{
		{"POST", "/api/ready", "", 405}, {"GET", "/api/requestsnot-a-route", "", 404}, {"GET", "/api/logsx", "", 404},
		{"POST", "/api/requests/", "GET, DELETE", 405}, {"POST", "/api/requests/upstream-snapshots", "GET, DELETE", 405},
		{"DELETE", "/api/requests/export", "GET", 405}, {"PUT", "/api/logs", "GET, DELETE", 405},
		{"POST", "/api/logs/history", "GET", 405}, {"DELETE", "/api/logs/stream", "GET", 405},
		{"POST", "/stats", "GET", 405}, {"DELETE", "/memory", "GET", 405},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.allow != "" {
			req.Header.Set("Authorization", "Bearer local-fixture")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want || tc.allow != "" && w.Header().Get("Allow") != tc.allow {
			t.Errorf("%s %s: HTTP %d, Allow %q; want %d %q", tc.method, tc.path, w.Code, w.Header().Get("Allow"), tc.want, tc.allow)
		}
	}
}

func TestConsoleMethodErrors(t *testing.T) {
	srv, _ := newTestServer(t, "local-fixture")
	h := srv.Handler()
	for _, path := range []string{
		"/stats", "/memory", "/rotation", "/rotation/summary", "/rotation/accounts",
		"/rotation/clear-cooldown", "/rotation/cleanup-ghosts", "/rotation/next",
		"/api/requests", "/api/requests/active", "/api/requests/stats", "/api/requests/options",
		"/api/requests/upstream-snapshots", "/api/requests/req_missing", "/api/requests/export",
		"/api/logs", "/api/logs/history", "/api/logs/stream",
		"/config/reconnect", "/config/keepalive", "/config/anti-truncation", "/config/thinking-levels",
	} {
		wrong := "POST"
		switch path {
		case "/rotation/clear-cooldown", "/rotation/cleanup-ghosts", "/rotation/next":
			wrong = "GET"
		}
		for _, method := range []string{"HEAD", wrong} {
			req := httptest.NewRequest(method, path+"?page=invalid", nil)
			req.Header.Set("Authorization", "Bearer local-fixture")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Content-Type") != "application/json" ||
				(method != "HEAD" && w.Body.String() != "{\"detail\":\"Method not allowed\"}\n") {
				t.Errorf("%s %s = %d, %v, %q", method, path, w.Code, w.Header(), w.Body.String())
			}
		}
	}
}

func TestLogArchiveSourceAndWriteFailuresFollowSelectedStorage(t *testing.T) {
	srv, _ := newTestServer(t, "log-fixture")
	h := srv.Handler()
	logging.Clear()
	t.Cleanup(logging.Clear)
	bad, good := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(bad, "logs.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logging.StopArchive)
	check := func(source string, rows, dropped float64) {
		t.Helper()
		page := readFixtureLogPage(t, h, "/api/logs/history?request_id=source-test")
		if page["source"] != source || page["dropped"] != dropped || page["total"] != rows ||
			page["count"] != rows || page["items"] == nil || !reflect.DeepEqual(page["logs"], page["items"]) {
			t.Fatalf("want %s, rows=%v, dropped=%v; got %v", source, rows, dropped, page)
		}
	}
	if logging.StartArchive(bad) == nil {
		t.Fatal("archive opened a directory as a file")
	}
	logging.WithContext("INFO", "requests", "source-test", "", "", "only in ring")
	check("memory", 1, 0)
	logging.Clear()
	check("memory", 0, 0)

	if err := logging.StartArchive(good); err != nil {
		t.Fatal(err)
	}
	check("archive", 0, 0)
	logging.WithContext("INFO", "requests", "source-test", "", "", "on disk")
	logging.Clear()
	check("archive", 1, 0)
	// This other request cannot be encoded. The failure is global, not filtered.
	logging.WithMeta("INFO", "requests", "other", "", "", "", map[string]any{"bad": make(chan int)}, "bad")
	w := historyV2Request(h, "/api/logs?request_id=other&category=all", "log-fixture")
	if w.Code != http.StatusInternalServerError || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("unencodable report returned HTTP %d: %q", w.Code, w.Body)
	}
	logging.Clear()
	if logging.StartArchive(bad) == nil {
		t.Fatal("unexpected archive replacement")
	}
	check("archive", 1, 1)
	logging.StopArchive()
	check("memory", 0, 0)
	if err := logging.StartArchive(good); err != nil {
		t.Fatal(err)
	}
	check("archive", 1, 0)
}

func TestLogArchivePartialReadFollowsAvailableFiles(t *testing.T) {
	srv, _ := newTestServer(t, "log-fixture")
	h := srv.Handler()
	dir := t.TempDir()
	if err := logging.StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logging.StopArchive)
	t.Cleanup(logging.Clear)
	logging.WithContext("INFO", "requests", "read-test", "", "", "active")
	check := func(id string, rows, dropped float64, partial bool) {
		t.Helper()
		for _, query := range []string{"", "&items_only=true"} {
			page := readFixtureLogPage(t, h, "/api/logs/history?request_id="+id+query)
			flag, present := page["partial"]
			if page["source"] != "archive" || page["dropped"] != dropped || page["total"] != rows ||
				page["count"] != rows || present != partial || (present && flag != true) {
				t.Fatalf("want rows=%v dropped=%v partial=%v, got %v", rows, dropped, partial, page)
			}
			if query == "" && !reflect.DeepEqual(page["logs"], page["items"]) || query != "" && page["logs"] != nil {
				t.Fatalf("unexpected logs alias for %q: %v", query, page)
			}
		}
	}
	check("read-test", 1, 0, false)
	// A directory works even in test environments that bypass file permissions.
	backup := filepath.Join(dir, "logs.jsonl.1")
	if err := os.Mkdir(backup, 0o700); err != nil {
		t.Fatal(err)
	}
	check("read-test", 1, 0, true)
	check("no-match", 0, 0, true)
	logging.WithMeta("INFO", "requests", "other", "", "", "", map[string]any{"bad": make(chan int)}, "bad")
	logging.Clear()
	check("read-test", 1, 1, true)
	if err := os.Remove(backup); err != nil {
		t.Fatal(err)
	}
	line := `{"level":"INFO","category":"model","request_id":"read-test","message":"backup"}`
	if err := os.WriteFile(backup, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	check("read-test", 2, 1, false)

	// Reuse a warm index only when the file can still be opened.
	if err := os.Chmod(backup, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(backup); err == nil {
		_ = f.Close() // Some systems and privileged users can still read the file.
	} else {
		check("read-test", 1, 1, true)
	}
	if err := os.Chmod(backup, 0o600); err != nil {
		t.Fatal(err)
	}
	check("read-test", 2, 1, false)
}

func TestRelatedLogsSampleOnlyTheRequestedActiveRun(t *testing.T) {
	s, _ := newTestServer(t, "log-fixture")
	h := s.Handler()
	logging.Clear()
	t.Cleanup(logging.Clear)
	const path = "/api/logs/history?with_running=true&request_id=req_run"
	const marker = "sampled_running"
	rec := history.Record{RequestID: "req_run", StartedAt: float64(time.Now().Unix()), Result: "running"}
	s.History.Begin(rec)
	s.History.Begin(history.Record{RequestID: "req_other", Result: "running"})
	if w := historyV2Request(h, path, ""); w.Code != 401 || bytes.Contains(w.Body.Bytes(), []byte(marker)) {
		t.Fatalf("unexpected unauthenticated response: %d %s", w.Code, w.Body)
	}
	check := func(query, source string, total float64, running bool) {
		t.Helper()
		page := readFixtureLogPage(t, h, path+query)
		if page["source"] != source || page["total"] != total {
			t.Fatalf("unexpected log response: %v", page)
		}
		value, present := page[marker]
		if running != present || (present && value != true) {
			t.Fatalf("running=%t: %v", running, page)
		}
	}
	if w := historyV2Request(h, path+"&with_running=bad", "log-fixture"); w.Code != 400 || bytes.Contains(w.Body.Bytes(), []byte(marker)) {
		t.Fatalf("unexpected invalid query response: %d %s", w.Code, w.Body)
	}
	check("", "memory", 0, true)
	check("&request_id=unknown", "memory", 0, false)
	if err := logging.StartArchive(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logging.StopArchive)
	logging.WithContext("INFO", "requests", "req_other", "", "", "other")
	check("&items_only=true", "archive", 0, true)
	logging.WithContext("INFO", "requests", rec.RequestID, "", "", "progress")
	check("&items_only=true", "archive", 1, true)
	logging.WithMeta("INFO", "requests", rec.RequestID, "", "", "finished", nil, "done")
	rec.Result = "success"
	s.History.Finish(rec)
	check("&items_only=true", "archive", 2, false)
	for _, uri := range []string{"/api/logs/history?with_running=true", "/api/logs/history?request_id=req_other", "/api/logs?request_id=req_other"} {
		if w := historyV2Request(h, uri, "log-fixture"); w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte(marker)) {
			t.Fatalf("unexpected active state at %s: %d %s", uri, w.Code, w.Body)
		}
	}
}

func TestLogArchivePositionsAreOptionalAndNotCached(t *testing.T) {
	s, _ := newTestServer(t, "log-fixture")
	h := s.Handler()
	t.Cleanup(logging.Clear)
	t.Cleanup(logging.StopArchive)
	read := func(query string, marked bool) {
		t.Helper()
		page := readFixtureLogPage(t, h, "/api/logs/history?items_only=true&request_id=position-test"+query)
		if page["count"] != float64(1) || page["logs"] != nil {
			t.Fatalf("unexpected page: %v", page)
		}
		pos, ok := page["positions"].([]any)
		if ok != marked || (marked && (len(pos) != 1 || pos[0] == "")) {
			t.Fatalf("unexpected position for %q", query)
		}
	}
	logging.WithContext("INFO", "requests", "position-test", "", "", "memory only")
	read("&with_positions=1", false)
	dir := t.TempDir()
	if err := logging.StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	logging.WithContext("INFO", "requests", "position-test", "", "", "writer")
	read("", false)
	read("&with_positions=1&with_positions=0", false)
	read("&with_positions=1", true)
	if w := historyV2Request(h, "/api/logs/history?with_positions=bad", "log-fixture"); w.Code != 400 {
		t.Fatal("invalid positions option accepted")
	}
	if err := os.Mkdir(filepath.Join(dir, "logs.jsonl.1"), 0700); err != nil {
		t.Fatal(err)
	}
	read("&with_positions=1", false)
}

type partialReportWriter struct {
	*httptest.ResponseRecorder
	writes, commits int
}

func (w *partialReportWriter) WriteHeader(status int) {
	w.commits++
	w.ResponseRecorder.WriteHeader(status)
}

func (w *partialReportWriter) Write(p []byte) (int, error) {
	w.writes++
	n, _ := w.ResponseRecorder.Write(p[:1])
	return n, io.ErrClosedPipe
}

func TestReportAbortsRatherThanWritingErrorAfterPartialResponse(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	w := &partialReportWriter{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest(http.MethodGet, "/api/logs", nil)
	r.Header.Set("Authorization", "Bearer fixture")
	defer func() {
		if got := recover(); got != http.ErrAbortHandler || w.Code != 200 || w.commits != 1 || w.writes != 1 || w.Body.String() != "{" {
			t.Fatalf("broken transport: panic=%v, HTTP %d, commits=%d, writes=%d, body=%q", got, w.Code, w.commits, w.writes, w.Body)
		}
	}()
	s.Handler().ServeHTTP(w, r)
}

// A buffering writer can accept a whole report and detect the output error
// only when asked to flush. The first byte has already reached the client.
type bufferedReportFailure struct{ http.ResponseWriter }

func (w bufferedReportFailure) Write(p []byte) (int, error) {
	_, err := w.ResponseWriter.Write(p[:1])
	return len(p), err
}

func (w bufferedReportFailure) FlushError() error {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	return io.ErrClosedPipe
}

func TestLogReportAbortsOnBufferedFlushFailure(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	h := s.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(bufferedReportFailure{w}, r)
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+"/api/logs", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer fixture")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(data) != "{" || err != io.ErrUnexpectedEOF {
		t.Fatalf("partial report: status %d, body %q, read error %v", resp.StatusCode, data, err)
	}
}
