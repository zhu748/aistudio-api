package api

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/requestmemory"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
)

func modelRequest(h http.Handler, path string, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, body)
	r.Header.Set("Authorization", "Bearer sk-test-key")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHistoryProtocolDuringUploadAndAfterRejection(t *testing.T) {
	s, _ := newTestServer(t, "")
	h := s.Handler()
	for path, protocol := range map[string]string{
		"/v1/chat/completions":                         "openai",
		"/v1/responses":                                "responses",
		"/v1/messages":                                 "claude",
		"/v1beta/models/fixture:generateContent":       "gemini",
		"/v1beta/models/fixture:streamGenerateContent": "gemini",
	} {
		var id string
		body := &onUpdateRead{Reader: strings.NewReader("{"), onRead: func() {
			running := s.History.Active()
			if len(running) != 1 || running[0].Protocol != protocol || running[0].Path != path {
				t.Fatalf("%s during upload: %+v", path, running)
			}
			id = running[0].RequestID
		}}
		w := modelRequest(h, path+"/?protocol=ignored", body)
		if w.Code != 400 || id == "" || w.Header().Get("X-Request-ID") != id || s.History.IsActive(id) {
			t.Fatalf("%s: HTTP %d id=%q want completed %q", path, w.Code, w.Header().Get("X-Request-ID"), id)
		}
		done, ok := s.History.Get(id)
		if !ok || done.Protocol != protocol || done.Path != path || done.StatusCode != w.Code {
			t.Errorf("%s after rejection: HTTP %d id=%q path=%q protocol=%q", path, w.Code, id, done.Path, done.Protocol)
		}
	}
}

func TestActiveRequestSummaryReportsElapsedTime(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	srv.History.Begin(history.Record{
		RequestID: "req_running", Result: "running",
		StartedAt: float64(time.Now().Add(-time.Minute).UnixMilli()) / 1000,
	})
	r := httptest.NewRequest(http.MethodGet, "/api/requests/active?summary=true", nil)
	r.Header.Set("Authorization", "Bearer admin-fixture")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	var result struct {
		Items []struct {
			ElapsedMs    int64 `json:"elapsed_ms"`
			AttemptCount int   `json:"attempt_count"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK ||
		len(result.Items) != 1 || result.Items[0].ElapsedMs < 60_000 || result.Items[0].AttemptCount != 0 {
		t.Fatalf("active request summary: status=%d body=%s err=%v", w.Code, w.Body, err)
	}
}

func TestHistoryRoutesReportDeadlineExpiry(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	h := srv.Handler()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	check := func(method, path string, code int) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, nil)
		req.Header.Set("Authorization", "Bearer admin-fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != code || code == http.StatusGatewayTimeout && !strings.Contains(w.Body.String(), "超时") {
			t.Errorf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body, code)
		}
	}
	for _, path := range []string{
		"/api/requests", "/api/requests?summary=true", "/api/requests/req_fixture", "/api/requests/options",
		"/api/requests/stats", "/api/requests/export", "/api/logs/history",
	} {
		check(http.MethodGet, path, http.StatusGatewayTimeout)
	}
	check(http.MethodDelete, "/api/requests", http.StatusGatewayTimeout)
	srv.StartShutdown()
	check(http.MethodGet, "/api/logs/history", http.StatusServiceUnavailable)
	srv.Settings.DataDir = filepath.Join(t.TempDir(), "unavailable")
	w := historyV2Request(h, "/api/requests/export", "admin-fixture")
	if w.Code != http.StatusServiceUnavailable || srv.exporting.Load() {
		t.Fatalf("shutdown export: HTTP %d, busy=%t", w.Code, srv.exporting.Load())
	}
}

func TestConfigRouteRejectsMultipleYAMLDocuments(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	before := config.Read()
	req := httptest.NewRequest(http.MethodPut, "/config/yaml", strings.NewReader(
		`{"yaml_content":"logging:\n  level: DEBUG\n---\nlogging:\n  level: ERROR\n"}`))
	req.Header.Set("Authorization", "Bearer admin-fixture")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || config.Revision() != before.Revision {
		t.Fatalf("PUT config = %d %s, revision changed=%v", w.Code, w.Body, config.Revision() != before.Revision)
	}
}

func TestCountTokensUsesModelBodyLimitAndBudget(t *testing.T) {
	srv, _ := newTestServer(t, "")
	srv.Settings.MaxRequestBytes = 2 << 20
	h := srv.Handler()
	large := `{"model":"claude","messages":[{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}]}`
	if w := modelRequest(h, "/v1/messages/count_tokens", strings.NewReader(large)); w.Code != 200 {
		t.Fatalf("countTokens accepted by configured limit: got %d %s", w.Code, w.Body)
	}
	srv.Memory = requestmemory.NewBudget(4096)
	partial := strings.NewReader(large)
	if w := modelRequest(h, "/v1/messages/count_tokens", struct{ io.Reader }{partial}); w.Code != 503 {
		t.Fatalf("countTokens budget exhausted: got %d %s", w.Code, w.Body)
	}
	if partial.Len() < len(large)-8192 || srv.Memory.Used() != 0 {
		t.Fatalf("expected early read stop and released reservation, read=%d used=%d", len(large)-partial.Len(), srv.Memory.Used())
	}
	srv.Settings.MaxRequestBytes = 1024
	if w := modelRequest(h, "/v1/messages/count_tokens", strings.NewReader(large)); w.Code != 413 {
		t.Fatalf("countTokens body too large: got %d %s", w.Code, w.Body)
	}
}

func TestAccountMutationRequiresExactActionPath(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	if err := srv.Store.Create(accounts.Meta{ID: "fixture", Tier: "Free"}, nil); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPut, "/api/accounts/fixture/tier/extra", strings.NewReader(`{"tier":"Ultra"}`))
	r.Header.Set("Authorization", "Bearer admin-fixture")
	srv.Handler().ServeHTTP(w, r)
	meta, ok := srv.Store.Get("fixture")
	if w.Code != http.StatusNotFound || !ok || meta.Tier != "Free" {
		t.Fatalf("extra path segments reached an account mutation: %d %+v", w.Code, meta)
	}
}

func TestLocalSignerWarmupIsVisibleAndDoesNotAdmitGeneration(t *testing.T) {
	srv, _ := newTestServer(t, "")
	srv.SetSignerStarting(true)
	h := srv.Handler()
	ready := httptest.NewRecorder()
	probe := httptest.NewRequest(http.MethodGet, "/api/ready", nil)
	probe.Header.Set("Authorization", "Bearer sk-test-key")
	h.ServeHTTP(ready, probe)
	if ready.Code != http.StatusServiceUnavailable || !strings.Contains(ready.Body.String(), `"signer_starting":true`) {
		t.Fatalf("readiness hid signer warmup: %d %s", ready.Code, ready.Body)
	}
	const body = `{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"test"}]}`
	res := modelRequest(h, "/v1/chat/completions", strings.NewReader(body))
	if res.Code != http.StatusServiceUnavailable || res.Header().Get("Retry-After") != "1" || !strings.Contains(res.Body.String(), "Local signer is starting") {
		t.Fatalf("model did not receive retryable warmup status: %d %s", res.Code, res.Body)
	}
	items, total, err := srv.History.QueryPage(t.Context(), 1, 10, history.QueryFilters{})
	if total != 0 || len(items) != 0 || err != nil {
		t.Fatalf("warmup generated a request history row: %d %+v %v", total, items, err)
	}
	srv.SetSignerStarting(false)
	res = modelRequest(h, "/v1/chat/completions", strings.NewReader(`{}`))
	if res.Code != http.StatusBadRequest {
		t.Fatalf("warmup flag did not clear: %d %s", res.Code, res.Body)
	}
}

func TestStreamingTimeoutContract(t *testing.T) {
	srv, _ := newTestServer(t, "")
	// Both listeners are local fixtures. The upstream blocks until the
	// request context is canceled, including when its headers have arrived.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	mockSigner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
	}))
	defer mockSigner.Close()
	srv.Client.Signer = waa.NewSigner(mockSigner.URL, "")
	originalURL := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	t.Cleanup(func() { transport.GenerateContentURL = originalURL })
	if err := srv.Store.Create(accounts.Meta{ID: "fixture", Enabled: true}, map[string]string{"SAPISID": "fixture-cookie"}); err != nil {
		t.Fatal(err)
	}

	h := srv.Handler()
	// The total timeout starts before preflight and signing. Give the
	// race-instrumented fixture enough time to reach its blocking upstream,
	// while keeping the first heartbeat well past the early-deadline case.
	srv.Settings.StreamHeartbeatInterval = 2
	srv.Settings.RequestTimeout = .3
	chat := `{"model":"gemini-3.8-flash","stream":true,"messages":[{"role":"user","content":"test"}]}`
	if w := modelRequest(h, "/v1/chat/completions", strings.NewReader(chat)); w.Code != http.StatusGatewayTimeout || strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(w.Body.String(), "Request exceeded total timeout") {
		t.Fatalf("early timeout: got %d %s", w.Code, w.Body)
	}

	// A late timeout requires a heartbeat to actually commit the response.
	// Leave a wide margin for local signing, SQLite and race instrumentation
	// under concurrent builds; a deadline before SSE startup is a valid 504.
	srv.Settings.StreamHeartbeatInterval = .02
	srv.Settings.RequestTimeout = 1.25
	srv.Settings.NonstreamKeepalive = true
	for _, tt := range []struct {
		path, body, want, forbidden string
	}{
		{"/v1/chat/completions", chat, `"code":504`, "data: [DONE]"},
		{"/v1/messages", chat, "event: error\n", "event: message_stop"},
		{"/v1/responses", `{"model":"gemini-3.8-flash","stream":true,"input":"test"}`, "event: response.failed", "event: response.completed"},
		{"/v1beta/models/gemini-3.8-flash:streamGenerateContent", `{"contents":[{"parts":[{"text":"test"}]}]}`, `"status":"DEADLINE_EXCEEDED"`, `"finishReason"`},
		{"/v1/chat/completions", strings.Replace(chat, `"stream":true`, `"stream":false`, 1), `"code":504`, `"choices"`},
	} {
		w := modelRequest(h, tt.path, strings.NewReader(tt.body))
		if w.Code != 200 || !strings.Contains(w.Body.String(), tt.want) || strings.Contains(w.Body.String(), tt.forbidden) {
			t.Fatalf("%s late timeout: got %d %s", tt.path, w.Code, w.Body)
		}
		if strings.HasPrefix(tt.path, "/v1beta/") && (!strings.HasPrefix(w.Body.String(), "\n\n") || strings.Contains(w.Body.String(), ": keepalive")) {
			t.Fatalf("Gemini SDK requires blank keepalive lines, got %q", w.Body.String())
		}
		if srv.Memory.Used() != 0 {
			t.Fatalf("%s leaked %d reserved bytes", tt.path, srv.Memory.Used())
		}
	}
}

func TestResumeOverflowAndDeliveryReceipt(t *testing.T) {
	srv, _ := newTestServer(t, "")
	reg := srv.resumes
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	owner, key := reg.ownerMAC("fixture"), reg.runMAC("large-stream")
	run, _ := reg.create(owner, key, "req_fixture", cancel, defaultGrace, nil)
	run.isSSE = true
	run.headersSet = true
	if !run.recordWrite(reg, []byte(": keepalive\n\n")) || reg.bytes != 0 {
		t.Fatal("comment consumed the replay budget")
	}
	if run.recordWrite(reg, make([]byte, resumeOwnerBytes+1)) || ctx.Err() != nil {
		t.Fatalf("exceeding the replay limit should discard the journal without canceling the producer: %v", ctx.Err())
	}
	if _, found, retired := reg.lookup(owner, key); !found || retired || reg.bytes != 0 {
		t.Fatalf("overflow journal state: found=%t retired=%t bytes=%d", found, retired, reg.bytes)
	}
	w := httptest.NewRecorder()
	srv.serveResume(w, httptest.NewRequest(http.MethodGet, "/v1/request-resume", nil), run, 0, false)
	if w.Code != 410 {
		t.Fatalf("expected exhausted journal to return 410, got %d", w.Code)
	}

	run, _ = reg.create(owner, reg.runMAC("error-stream"), "req_fixture", cancel, defaultGrace, nil)
	run.isSSE = true
	run.headersSet = true
	if !run.recordWrite(reg, []byte("data: first\n\ndata: unfinished")) {
		t.Fatal("failed to record fixture")
	}
	run.finish(reg, time.Second)
	srv.History.Finish(history.Record{
		RequestID: "req_fixture", StartedAt: float64(time.Now().Unix()),
		Result: "error", StatusCode: 200, Error: "upstream closed", DeliveryState: "awaiting_delivery",
	})
	w = httptest.NewRecorder()
	srv.serveResume(w, httptest.NewRequest(http.MethodGet, "/v1/request-resume", nil), run, 0, false)
	if w.Code != http.StatusGone || !strings.Contains(w.Body.String(), "replay_unavailable") || strings.Contains(w.Body.String(), "data: first") {
		t.Fatalf("a truncated stream must not replay as a successful prefix, got %d %q", w.Code, w.Body)
	}
	row, _ := srv.History.Get("req_fixture")
	if row.Result != "error" || row.Error != "upstream closed" || row.DeliveryState != "awaiting_delivery" {
		t.Fatalf("a truncated replay incorrectly marked delivery: %+v", row)
	}
}

func TestConfigAndAccountSnapshots(t *testing.T) {
	srv, _ := newTestServer(t, "admin-password")
	t.Setenv("AISTUDIO_KEEPALIVE_URL", "https://keepalive.example/")
	srv.Settings.KeepaliveURL = "https://keepalive.example/"
	yamlText := "# Human-authored comment\napi_keys: [sk-test-key]\nnetwork:\n  disconnect_grace_seconds: '42'\n"
	if err := config.WriteYAML(yamlText); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	call := func(method, path, body, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := call(http.MethodGet, "/config", "", "admin-password")
	var doc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc["yaml_content"] != yamlText || doc["yaml_revision"] != config.Revision() {
		t.Fatalf("editor snapshot: status=%d body=%s err=%v", w.Code, w.Body, err)
	}
	if srv.resumeGrace() != 42*time.Second {
		t.Fatal("stored decimal-string grace did not reach the runtime")
	}
	w = call(http.MethodGet, "/config/keepalive", "", "admin-password")
	var ka struct {
		EnvOverrides map[string]string `json:"env_overrides"`
		Override     bool              `json:"runtime_override_active"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ka); err != nil || ka.Override || ka.EnvOverrides["url"] != "AISTUDIO_KEEPALIVE_URL" {
		t.Fatalf("keepalive environment metadata: %s", w.Body)
	}
	w = call(http.MethodPut, "/config/keepalive", `{"url":"","interval":30,"allow_private":false}`, "admin-password")
	if err := json.Unmarshal(w.Body.Bytes(), &ka); err != nil || w.Code != 200 || !ka.Override || srv.Settings.KeepaliveURL != "" {
		t.Fatalf("keepalive runtime override: %d %s", w.Code, w.Body)
	}

	proxy := "http://fixture-user:fixture-password@proxy.example:8080"
	if err := srv.Store.Create(accounts.Meta{ID: "acct", Name: "Fixture", Enabled: true, ProxyURL: &proxy}, nil); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodPost, "/api/accounts/acct/toggle", `{"enabled":`, "admin-password"); w.Code != 400 {
		t.Fatalf("malformed toggle accepted: %d %s", w.Code, w.Body)
	}
	account, _ := srv.Store.Get("acct")
	if !account.Enabled {
		t.Fatal("malformed toggle changed the account")
	}
	srv.Settings.WebPassword = ""
	w = call(http.MethodGet, "/api/accounts", "", "sk-test-key")
	if w.Code != 200 || strings.Contains(w.Body.String(), "fixture-password") {
		t.Fatalf("account proxy credentials exposed: %d %s", w.Code, w.Body)
	}

	w = call(http.MethodGet, "/v1beta/models?pageToken=1&pageSize="+strconv.Itoa(math.MaxInt), "", "sk-test-key")
	if w.Code != 200 {
		t.Fatalf("large model page size: %d %s", w.Code, w.Body)
	}
}
