package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/upstreamdump"
)

func historyV2Request(h http.Handler, path, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestPythonPortInvalidHistoryFiltersNeverBroadenRead(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	for _, row := range []history.Record{
		{RequestID: "req_single", StartedAt: float64(time.Now().Unix()), Result: "success"},
		{RequestID: "req_twice", StartedAt: float64(time.Now().Unix()), Result: "success", Attempts: []history.Attempt{{StatusCode: 502}, {StatusCode: 200}}},
	} {
		s.History.Finish(row)
	}
	h := s.Handler()
	for _, path := range []string{
		"/api/requests?page=0", "/api/requests?page_size=201",
		"/api/requests?page_size=", "/api/requests?summary=not-a-bool",
		"/api/requests?retried=unknown", "/api/requests?min_elapsed_ms=-1",
		"/api/requests?search=" + url.QueryEscape(strings.Repeat("界", 257)),
		"/api/requests/export?since=invalid-filter-fixture", "/api/requests/export?since=%FF",
		"/api/requests/export?since=0x1p0", "/api/requests/export?until=NaN",
		"/api/requests/export?items_only=never",
		"/api/requests?until=1e-999", "/api/requests/export?until=-1e-999",
		"/api/requests/stats?since=1.0e-999", "/api/requests?min_elapsed_ms=1e-9_99",
		"/api/requests/export?search=%ZZ",
		"/api/requests/active?summary=never", "/api/requests/stats?lookback_hours=337",
		"/api/requests/stats?since=1&since=bad",
		"/api/requests/req_single/payload?download=never",
		"/api/logs?limit=invalid", "/api/logs/stream?limit=invalid",
		"/api/logs/history?page_size=501", "/api/logs/history?items_only=not-a-bool",
	} {
		t.Run(path, func(t *testing.T) {
			w := historyV2Request(h, path, "admin-fixture")
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "INVALID_ARGUMENT") ||
				strings.Contains(w.Body.String(), "invalid-filter-fixture") || strings.Contains(w.Body.String(), "req_twice") ||
				w.Header().Get("X-AIStudio-Export-Count") != "" {
				t.Fatalf("invalid query was not safely rejected: %d %q", w.Code, w.Body.String())
			}
		})
	}
	for _, since := range []string{"0", "-0.00e999", "0_0.000e1", "5e-324"} {
		if w := historyV2Request(h, "/api/requests?since="+since, "admin-fixture"); w.Code != 200 {
			t.Errorf("valid since=%s: HTTP %d", since, w.Code)
		}
	}
	w := historyV2Request(h, "/api/requests/export?retried=true&retried=&search="+strings.Repeat("x", 257), "admin-fixture")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "invalid query parameter retried") {
		t.Fatalf("expected the last retry value to fail before the overlong search: %d %s", w.Code, w.Body)
	}
	w = historyV2Request(h, "/api/requests?retried=no&retried=t&page_size=1.0&summary=on", "admin-fixture")
	var filtered struct {
		Total    int `json:"total"`
		PageSize int `json:"page_size"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &filtered); err != nil || w.Code != 200 || filtered.Total != 1 || filtered.PageSize != 1 {
		t.Fatalf("varied valid filters must obey last-value and boolean semantics: %d %s", w.Code, w.Body)
	}
	w = historyV2Request(h, "/api/requests?search="+url.QueryEscape(strings.Repeat("界", 256)), "admin-fixture")
	if w.Code != 200 {
		t.Fatalf("256 Unicode code points should remain valid: %d %s", w.Code, w.Body)
	}
}

func TestPythonPortLegacyCaptureIsOptInReadOnlyAndScrubbed(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	dir := filepath.Join(s.Settings.DataDir, "dumps")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	makeRow := func(id string) {
		t.Helper()
		s.History.Finish(history.Record{RequestID: id, StartedAt: float64(time.Now().Unix()),
			Method: "POST", Path: "/v1/chat/completions", Result: "success"})
	}
	fixture := []byte(`{"req_id":"req_python","raw_body":"private-legacy-raw","body":{"messages":[{"role":"user","content":"legacy-visible"}],"serviceCredential":{"value":"private-legacy-secret"},"reference_id":9007199254740993},"client_request":{"source":"client","method":"POST","target":"/v1/chat/completions?key=private-legacy-query","http_version":"HTTP/2","headers":[["content-type","application/json"],["x-service-credential","private-legacy-header"],["x-other","private-legacy-opaque"]],"body_bytes":400,"body_encoding":"utf-8","body":"{\"prompt\":\"private-legacy-raw\"}","complete":true}}`)
	path := "/api/requests/req_python/payload"
	for _, id := range []string{"req_python", "req_link", "req_bad", "req_big", "req_binary", "req_mismatch", "req_fresh"} {
		makeRow(id)
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("req_python", fixture)
	write("req_bad", []byte(`{"req_id":"req_bad","body":{}}`+"garbage"))
	write("req_big", []byte(strings.Repeat(" ", 2<<20)))
	write("req_binary", []byte(`{"req_id":"req_binary","body":"(non-JSON payload omitted)","client_request":{"source":"client","body_encoding":"base64","body":"cHJpdmF0ZQ=="}}`))
	write("req_mismatch", fixture)
	write("req_missingrow", []byte(`{"req_id":"req_missingrow","body":{"prompt":"other"}}`))
	outside := filepath.Join(s.Settings.DataDir, "outside.json")
	if err := os.WriteFile(outside, []byte(`{"req_id":"req_link","body":{"prompt":"outside-directory"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	linkErr := os.Symlink(outside, filepath.Join(dir, "req_link.json"))
	s.History.Finish(history.Record{RequestID: "req_fresh", StartedAt: float64(time.Now().Unix()), Result: "success",
		Payload: json.RawMessage(`{"messages":"fresh-payload"}`)})
	write("req_fresh", []byte(`{"req_id":"req_fresh","body":{"messages":"legacy-shadow"}}`))
	w := historyV2Request(h, path, "admin-fixture")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"available":false`) {
		t.Fatalf("default legacy read: %d %s", w.Code, w.Body)
	}
	s.Settings.ReadLegacyClientDumps = true
	w = historyV2Request(h, path, "")
	if w.Code != 401 {
		t.Fatalf("legacy read without credential: %d %s", w.Code, w.Body)
	}
	w = historyV2Request(h, path+"?download=1", "admin-fixture")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="req_python.client.json"` {
		t.Fatalf("legacy download: %d %s %v", w.Code, w.Body, w.Header())
	}
	if strings.Contains(w.Body.String(), "private-legacy-") || !strings.Contains(w.Body.String(), "legacy-visible") ||
		!strings.Contains(w.Body.String(), "9007199254740993") || !strings.Contains(w.Body.String(), "application/json") {
		t.Fatalf("wrong legacy projection: %s", w.Body)
	}
	w = historyV2Request(h, path+"?preview=1", "admin-fixture")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "已脱敏") || !strings.Contains(w.Body.String(), `"available":true`) {
		t.Fatalf("legacy preview not labeled: %d %s", w.Code, w.Body)
	}
	for _, id := range []string{"req_bad", "req_big", "req_binary", "req_mismatch", "req_link"} {
		if id == "req_link" && linkErr != nil {
			continue
		}
		w := historyV2Request(h, "/api/requests/"+id+"/payload", "admin-fixture")
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"available":false`) {
			t.Fatalf("invalid legacy capture %s: %d %s", id, w.Code, w.Body)
		}
	}
	w = historyV2Request(h, "/api/requests/req_missingrow/payload", "admin-fixture")
	if w.Code != 404 {
		t.Fatalf("orphaned sidecar visible: %d %s", w.Code, w.Body)
	}
	w = historyV2Request(h, "/api/requests/req_fresh/payload", "admin-fixture")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "fresh-payload") || strings.Contains(w.Body.String(), "legacy-shadow") {
		t.Fatalf("legacy record shadowed new data: %d %s", w.Code, w.Body)
	}
	stored, found := s.History.Get("req_python")
	before, err := os.ReadFile(filepath.Join(dir, "req_python.json"))
	if err != nil || !found || len(stored.Payload) != 0 || stored.ClientBody != "" || string(before) != string(fixture) {
		t.Fatal("reading legacy capture unexpectedly rewrote history or sidecar")
	}
	s.Settings.WebPassword = ""
	w = historyV2Request(s.Handler(), path, "sk-test-key")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"available":false`) {
		t.Fatalf("API-key-only session can view legacy capture: %d %s", w.Code, w.Body)
	}
}

func TestPythonPortUnverifiedRequestBodyDoesNotEnterHistory(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	s.Settings.DumpToFile = true
	h := s.Handler()
	for _, body := range []string{
		`{"model":"fixture","customCredential":{"value":"opaque-audit-secret"}`,
		`{"model":"fixture","customCredential":{"value":"opaque-audit-secret"},"prompt":"` + string([]byte{0xff}) + `"}`,
	} {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer sk-test-key")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		id := w.Header().Get("X-Request-ID")
		rec, found := s.History.Get(id)
		if w.Code != 400 || !found || strings.Contains(rec.ClientBody+string(rec.Payload), "opaque-audit-secret") ||
			!utf8.ValidString(rec.ClientBody) || rec.ClientBodyBytes != len(body) || rec.ClientBodyTruncated {
			t.Fatalf("wrong storage capture from invalid request: status=%d found=%t storedPayload=%d storedBody=%d bytes=%d expectedBytes=%d truncated=%t",
				w.Code, found, len(rec.Payload), len(rec.ClientBody), rec.ClientBodyBytes, len(body), rec.ClientBodyTruncated)
		}
		w = historyV2Request(h, "/api/requests/"+id+"/payload", "admin-fixture")
		if w.Code != 200 || strings.Contains(w.Body.String(), "opaque-audit-secret") || !strings.Contains(w.Body.String(), `"available":false`) {
			t.Fatalf("unverified client capture available: %d %d bytes", w.Code, w.Body.Len())
		}
	}
}

func TestLargeValidClientCaptureIsStoredWithoutLimit(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	s.Settings.DumpToFile = true
	h := s.Handler()
	padding := strings.Repeat("界", 92<<10) // 276 KiB of UTF-8 alone (> former 256 KiB cap)
	body := `{"model":"fixture","customCredential":{"value":"opaque-audit-secret"},"padding":"` + padding + `"}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer sk-test-key")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	id := w.Header().Get("X-Request-ID")
	rec, found := s.History.Get(id)
	if w.Code != 400 || !found || rec.ClientBodyTruncated || rec.ClientBodyBytes != len(body) ||
		len(rec.Payload) <= 256<<10 || strings.Contains(string(rec.Payload), "opaque-audit-secret") ||
		!strings.Contains(string(rec.Payload), `"customCredential":"***"`) {
		t.Fatalf("large valid capture wrong: status=%d found=%t storedPayload=%d bytes=%d expectedBytes=%d truncated=%t",
			w.Code, found, len(rec.Payload), rec.ClientBodyBytes, len(body), rec.ClientBodyTruncated)
	}
	var preview struct {
		Available bool `json:"available"`
		Payload   struct {
			Client struct {
				Body             string `json:"body"`
				BodyBytes        int    `json:"body_bytes"`
				Truncated        bool   `json:"truncated"`
				PreviewTruncated bool   `json:"preview_truncated"`
			} `json:"client_request"`
		} `json:"payload"`
	}
	pw := historyV2Request(h, "/api/requests/"+id+"/payload?preview=1", "admin-fixture")
	if err := json.Unmarshal(pw.Body.Bytes(), &preview); pw.Code != 200 || err != nil || !preview.Available ||
		preview.Payload.Client.Truncated || !preview.Payload.Client.PreviewTruncated ||
		len(preview.Payload.Client.Body) > 32<<10 || preview.Payload.Client.BodyBytes != len(body) {
		t.Fatalf("large capture preview wrong: code=%d err=%v available=%t len=%d bytes=%d truncated=%t previewTruncated=%t",
			pw.Code, err, preview.Available, len(preview.Payload.Client.Body), preview.Payload.Client.BodyBytes,
			preview.Payload.Client.Truncated, preview.Payload.Client.PreviewTruncated)
	}
	var download struct {
		Body             string `json:"body"`
		BodyBytes        int    `json:"body_bytes"`
		Complete         bool   `json:"complete"`
		Truncated        bool   `json:"truncated"`
		PreviewTruncated bool   `json:"preview_truncated"`
	}
	dw := historyV2Request(h, "/api/requests/"+id+"/payload?download=1", "admin-fixture")
	if err := json.Unmarshal(dw.Body.Bytes(), &download); dw.Code != 200 || err != nil ||
		!download.Complete || download.Truncated || download.PreviewTruncated ||
		download.BodyBytes != len(body) || len(download.Body) <= 256<<10 ||
		strings.Contains(download.Body, "opaque-audit-secret") || !strings.Contains(download.Body, padding) {
		t.Fatalf("large capture download wrong: code=%d err=%v bodyLen=%d bytes=%d complete=%t truncated=%t previewTruncated=%t",
			dw.Code, err, len(download.Body), download.BodyBytes, download.Complete, download.Truncated, download.PreviewTruncated)
	}
}

func TestDashboardReportsAreNotStored(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	h := s.Handler()
	for _, path := range []string{"/stats", "/memory", "/api/logs", "/api/logs/history", "/api/requests", "/api/requests?summary=1", "/api/requests/options", "/api/requests/stats"} {
		w := historyV2Request(h, path, "fixture")
		if w.Code != 200 || w.Result().Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: HTTP %d, Cache-Control %q", path, w.Code, w.Header().Get("Cache-Control"))
		}
	}
}

func TestClearRejectsFiltersWithoutErasingRecords(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	const marker = "req_clear_fixture"
	s.History.Finish(history.Record{RequestID: marker, StartedAt: float64(time.Now().Unix()), Result: "success"})
	logging.Info("model", marker)
	for _, target := range []string{
		"/api/requests?result=success", "/api/requests?search=%ZZ",
		"/api/logs?search=abc", "/api/logs?with_cursor=invalid",
		"/api/logs?with_cursor=1&with_cursor=0",
	} {
		r := httptest.NewRequest(http.MethodDelete, target, nil)
		r.Header.Set("Authorization", "Bearer admin-fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "INVALID_ARGUMENT") {
			t.Errorf("DELETE %s: %d %s", target, w.Code, w.Body)
		}
	}
	for _, path := range []string{"/api/requests", "/api/logs"} {
		if w := historyV2Request(h, path+"?search="+marker, "admin-fixture"); !strings.Contains(w.Body.String(), marker) {
			t.Errorf("%s lost its fixture after rejected DELETE: %s", path, w.Body)
		}
	}
}

func TestPythonPortLogStreamNegotiatesCursorAndNormalizesLevel(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	for _, badQuery := range []string{"with_cursor=typo", "with_cursor=1&snapshot_positions=typo"} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/logs/stream?"+badQuery, nil)
		req.Header.Set("Authorization", "Bearer admin-fixture")
		bad := httptest.NewRecorder()
		h.ServeHTTP(bad, req)
		cancel()
		if bad.Code != http.StatusBadRequest || strings.HasPrefix(bad.Header().Get("Content-Type"), "text/event-stream") {
			t.Fatalf("invalid cursor parameter reached SSE: %d %s", bad.Code, bad.Body)
		}
	}
	for _, tc := range []struct {
		name, query, level string
		cursor, positions  bool
	}{
		{"omitted", "level=%20debug%20", "DEBUG", false, false},
		{"opt-out", "level=unknown&with_cursor=off", "INFO", false, false},
		{"opt-in", "level=warning&with_cursor=t", "WARNING", true, false},
		{"positions", "with_cursor=1&snapshot_positions=1", "INFO", true, true},
		{"no-cursor", "snapshot_positions=1&level=WaRn", "WARNING", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Negotiation depends on the SSE frames, not a real socket.
				// Keep the stream lifetime and its polling ticker in the
				// same virtual clock; the transport has dedicated tests.
				previous := s.lifetime
				lifetime, stopLifetime := context.WithCancel(t.Context())
				s.lifetime = lifetime
				defer func() { stopLifetime(); s.lifetime = previous }()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				marker := "audit-cursor-" + tc.name
				logging.Warning("model", "%s before", marker)
				before, _ := logging.RecentSnapshot(tc.level, 1, marker, "asc", "model", "", "", "")
				if len(before) != 1 {
					t.Fatal("missing fixture")
				}
				logging.Warning("model", "filtered row advances the snapshot watermark")
				r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/logs/stream?search="+marker+"&"+tc.query, nil)
				r.Header.Set("Authorization", "Bearer admin-fixture")
				response := httptest.NewRecorder()
				done := make(chan struct{})
				go func() { h.ServeHTTP(response, r); close(done) }()
				// Initial snapshot emitted. Then append a log and let the
				// half-second production poll advance on the virtual clock.
				synctest.Wait()
				if !tc.cursor {
					logging.Clear()
				}
				logging.Warning("model", "%s after", marker)
				time.Sleep(500 * time.Millisecond)
				synctest.Wait()
				cancel()
				<-done
				if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/event-stream") ||
					response.Result().Header.Get("Cache-Control") != "no-store, no-transform" {
					t.Fatalf("unexpected stream status %d: %v", response.Code, response.Header())
				}
				scanner := bufio.NewScanner(response.Body)
				read := func(want string) map[string]json.RawMessage {
					t.Helper()
					event := ""
					for scanner.Scan() {
						line := scanner.Text()
						if text, ok := strings.CutPrefix(line, "event: "); ok {
							event = text
						}
						if data, ok := strings.CutPrefix(line, "data: "); ok {
							var got map[string]json.RawMessage
							if err := json.Unmarshal([]byte(data), &got); err != nil || event != want {
								t.Fatalf("want %s, got %s: %s (%v)", want, event, data, err)
							}
							return got
						}
					}
					t.Fatalf("missing %s: %v", want, scanner.Err())
					return nil
				}
				ready := read("ready")
				if string(ready["level"]) != `"`+tc.level+`"` || (ready["ring_id"] != nil) != tc.cursor ||
					(ready["ring_seq"] != nil) != tc.cursor {
					t.Fatalf("wrong ready negotiation: %+v", ready)
				}
				snapshot := read("snapshot")
				var rows []map[string]json.RawMessage
				if err := json.Unmarshal(snapshot["logs"], &rows); err != nil || len(rows) != 1 ||
					(rows[0]["ring_seq"] != nil) != tc.positions || (snapshot["ring_seq"] != nil) != tc.cursor {
					t.Fatalf("wrong snapshot cursor shape: %s %s", snapshot["ring_seq"], snapshot["logs"])
				}
				if tc.positions {
					var pos, mark int64
					if json.Unmarshal(rows[0]["ring_seq"], &pos) != nil || json.Unmarshal(snapshot["ring_seq"], &mark) != nil || pos != before[0].RingSeq || mark <= pos {
						t.Fatalf("expected row %d before watermark; got %d and %d", before[0].RingSeq, pos, mark)
					}
				}
				entry := read("log")
				if !strings.Contains(string(entry["message"]), "after") || (entry["ring_seq"] != nil) != tc.cursor {
					t.Fatalf("wrong incremental cursor shape: %+v", entry)
				}
				ping := logStreamStats(1, 2, 3, tc.cursor)
				if (ping["ring_seq"] != nil) != tc.cursor || ping["ring_id"] != nil {
					t.Fatalf("wrong heartbeat shape: %+v", ping)
				}
			})
		})
	}
}

func TestRequestStatsPercentilesAcrossModelsAndAccounts(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	now := float64(time.Now().Unix()) - 1
	for _, row := range []history.Record{
		{RequestID: "r1", Model: "models/x", AccountID: "a", ElapsedMs: new(10.0), FirstByteMs: new(1.0)},
		{RequestID: "r2", Model: "x", AccountID: "a", ElapsedMs: new(20.0)},
		{RequestID: "r3", Model: "x", AccountID: "b", ElapsedMs: new(110.0), FirstByteMs: new(11.0)},
		{RequestID: "r4", Model: "y", AccountID: "a", ElapsedMs: new(80.0), FirstByteMs: new(8.0)},
	} {
		row.StartedAt, row.Result = now, "success"
		s.History.Finish(row)
	}
	// Interrupted requests count towards totals but have neither timing.
	s.History.Begin(history.Record{RequestID: "r5", StartedAt: now, Model: "z", AccountID: "c", Result: "running"})
	if err := s.History.RecoverInterrupted(); err != nil {
		t.Fatal(err)
	}

	w := historyV2Request(s.Handler(), "/api/requests/stats", "admin-fixture")
	var response struct {
		Totals           map[string]any
		Models, Accounts map[string]map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != 200 {
		t.Fatalf("stats: HTTP %d, %v", w.Code, err)
	}
	check := func(name string, group map[string]any, count float64, p50, p95, first50, first95 any) {
		t.Helper()
		if group["requests"] != count || group["latency_p50_ms"] != p50 || group["latency_p95_ms"] != p95 ||
			group["first_byte_p50_ms"] != first50 || group["first_byte_p95_ms"] != first95 {
			t.Errorf("unexpected %s stats: %+v", name, group)
		}
	}
	check("total", response.Totals, 5, 50.0, 105.5, 8.0, 10.7)
	check("model x", response.Models["x"], 3, 20.0, 101.0, 6.0, 10.5)
	check("account a", response.Accounts["a"], 3, 20.0, 74.0, 4.5, 7.65)
	check("model y", response.Models["y"], 1, 80.0, 80.0, 8.0, 8.0)
	check("model z", response.Models["z"], 1, nil, nil, nil, nil)
}

func TestDashboardExcludesPendingReceiptsWithoutHidingHistory(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	h := s.Handler()
	now := float64(time.Now().Unix() - 1)
	for _, row := range []history.Record{
		{RequestID: "req_ordinary", Result: "success"},
		{RequestID: "req_expired", Result: "cancelled", DeliveryState: "expired"},
		{RequestID: "req_new", Result: "success", DeliveryState: "awaiting_delivery"},
		{RequestID: "req_error", Result: "error", DeliveryState: "awaiting_delivery"},
		{RequestID: "req_old", Result: "awaiting_delivery"},
	} {
		row.StartedAt, row.Model, row.AccountID, row.KeyID = now, "models/fixture", "a", "k"
		if row.DeliveryState == "awaiting_delivery" || row.Result == "awaiting_delivery" {
			row.Usage = map[string]any{"total_tokens": 99}
			row.Attempts = []history.Attempt{{}, {}}
			row.FirstByteMs = new(4.0)
		}
		s.History.Finish(row)
	}
	// Ordinary history and exports describe the producer before delivery.
	for _, path := range []string{"/api/requests", "/api/requests?summary=true", "/api/requests/export"} {
		w := historyV2Request(h, path, "dashboard")
		var page struct {
			Items []history.Record
			Total int
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != 200 ||
			len(page.Items) != 5 || page.Total != 5 {
			t.Errorf("%s: status %d, count %d/%d, want 5, err %v", path, w.Code, len(page.Items), page.Total, err)
		}
	}
	w := historyV2Request(h, "/api/requests/stats?model=fixture&account_id=a", "dashboard")
	var stats struct {
		Totals                 map[string]any
		Models, Accounts, Keys map[string]map[string]any
		Series                 []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil || w.Code != 200 {
		t.Fatalf("stats: status %d, err %v", w.Code, err)
	}
	check := func(group map[string]any) {
		t.Helper()
		if group["requests"] != 2.0 || group["success"] != 1.0 || group["success_rate"] != 50.0 ||
			group["errors"] != 1.0 || group["attempts"] != 0.0 || group["first_byte_p50_ms"] != nil ||
			group["total_tokens"] != 0.0 {
			t.Errorf("pending receipt counted in final metrics: %v", group)
		}
	}
	check(stats.Totals)
	check(stats.Models["fixture"])
	check(stats.Accounts["a"])
	check(stats.Keys["k"])
	check(stats.Models["fixture"]["accounts"].([]any)[0].(map[string]any))
	for _, bucket := range stats.Series {
		if bucket["requests"] != 0.0 {
			check(bucket)
		}
	}
}

func TestRequestDetailRouteSegments(t *testing.T) {
	s, dir := newTestServer(t, "admin-fixture")
	upstreamdump.SetDir(dir)
	s.History.Finish(history.Record{RequestID: "req_one", Result: "success", StartedAt: float64(time.Now().Unix())})
	h := s.Handler()
	for _, tc := range []struct {
		path     string
		code     int
		contains string
	}{
		{"req_one", 200, `"request_id":"req_one"`},
		{"req_one/", 200, `"request_id":"req_one"`},
		{"req_one/unknown", 404, "Not found"},
		{"req_one%2Fpayload", 200, `"available":false`},
		{"req_one/upstream", 200, `"sampled_running":false`},
		{"req_one/payload%2Fextra", 404, "Not found"},
		{"req_one/upstream/", 200, `"sampled_running":false`},
		{"req_one%252Fpayload", 400, "无效的请求 ID"},
		{"req_bad!/unknown", 400, "无效的请求 ID"},
		{"req_bad!/unknown/extra", 404, "Not found"},
		{"req_absent/unknown", 404, "请求记录不存在"},
		{"req_absent/payload/extra", 404, "Not found"},
		{"other/payload", 404, "Not found"},
	} {
		w := historyV2Request(h, "/api/requests/"+tc.path, "admin-fixture")
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.contains) {
			t.Errorf("%s: got %d %s, want %d containing %q", tc.path, w.Code, w.Body, tc.code, tc.contains)
		}
	}
}

func TestRequestPreviewRunningSampleIsNotAnArchiveField(t *testing.T) {
	s, dir := newTestServer(t, "admin-fixture")
	upstreamdump.SetDir(dir)
	h := s.Handler()
	const id = "req_sample"
	const path = "/api/requests/" + id + "/"
	get := func(suffix string) *httptest.ResponseRecorder {
		return historyV2Request(h, path+suffix, "admin-fixture")
	}
	check := func(running, available bool) {
		t.Helper()
		for _, suffix := range []string{"payload?preview=true", "upstream"} {
			w := get(suffix)
			var doc map[string]any
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" ||
				json.Unmarshal(w.Body.Bytes(), &doc) != nil || doc["available"] != available ||
				doc["sampled_running"] != running {
				t.Fatalf("%s: want running=%t available=%t; got %d %v %s", suffix, running, available, w.Code, w.Header(), w.Body)
			}
		}
	}
	rec := history.Record{RequestID: id, Result: "running", StartedAt: float64(time.Now().Unix())}
	s.History.Begin(rec)
	check(true, false)
	rec.Result = "success"
	rec.DeliveryState = "awaiting_delivery"
	s.History.Finish(rec)
	check(false, false)

	const raw = `{"sampled_running":"from file","response":{"body":"sample"}}`
	if err := os.WriteFile(filepath.Join(dir, id+".upstream.ok.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	rec.Result, rec.DeliveryState = "running", ""
	rec.Payload = json.RawMessage(`{"message":"body"}`)
	s.History.Begin(rec)
	check(true, true)
	for _, suffix := range []string{"payload?preview=true", "upstream"} {
		if w := historyV2Request(h, path+suffix, ""); w.Code != 401 || strings.Contains(w.Body.String(), "sampled_running") {
			t.Fatalf("unauthorized %s: %d %s", suffix, w.Code, w.Body)
		}
	}
	for _, suffix := range []string{"payload", "payload?download=true&preview=true"} {
		if w := get(suffix); w.Code != 200 || strings.Contains(w.Body.String(), "sampled_running") {
			t.Fatalf("non-preview %s: %d %s", suffix, w.Code, w.Body)
		}
	}
	if w := get("upstream?download=1"); w.Code != 200 || w.Body.String() != raw {
		t.Fatalf("changed archive: %d %s", w.Code, w.Body)
	}
	rec.Result = "timeout"
	s.History.Finish(rec)
	check(false, true)
}
