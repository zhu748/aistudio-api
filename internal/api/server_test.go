package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
	"aistudioapi/internal/gateway"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/upstreamdump"
	"aistudioapi/internal/waa"
)

func newTestServer(t *testing.T, webPassword string) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	// Configuration routes can rebind the process-wide snapshot directory.
	// Restore it before TempDir cleanup, fencing queued writes to the old path.
	dumpDir := upstreamdump.Dir()
	t.Cleanup(func() { upstreamdump.SetDir(dumpDir) })
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
api_keys:
  - name: Primary
    key: sk-test-key
network:
  disconnect_grace_seconds: 30
anti_truncation:
  enabled: false
  tool_name: router_emit
  model_variants:
    enabled: true
    models:
      - gemini-3.8-flash
logging:
  level: INFO
  upstream_snapshot_keep: 5
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	staticDir := filepath.Join(dir, "static")
	_ = os.MkdirAll(filepath.Join(staticDir, "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html><body>SPA</body></html>"), 0o644)
	_ = os.WriteFile(filepath.Join(staticDir, "assets", "app.js"), []byte("console.log('ok');"), 0o644)

	settings := &config.Settings{
		DataDir:                 dir,
		WebPassword:             webPassword,
		AllowNoAuth:             webPassword == "",
		APIKeys:                 map[string]struct{}{},
		MaxRequestBytes:         1 << 20,
		MaxConcurrentRequests:   10,
		InflightMemoryBytes:     16 << 20,
		ImportBundleMaxBytes:    1 << 20,
		RequestHistory:          true,
		HistoryDays:             7,
		HistoryMaxRows:          1000,
		StreamHeartbeatInterval: 15,
		KeepaliveInterval:       60,
	}
	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rot := rotator.New(store, filepath.Join(dir, "rotator.json"), false)
	mgr := transport.NewManager()
	t.Cleanup(mgr.CloseIdleConnections)
	signer := waa.NewSigner("http://127.0.0.1:8081", "")
	sess := gateway.NewSession(mgr, signer)
	client := gateway.NewClient(sess, mgr, signer, settings)
	disc := gateway.NewDiscovery(client)
	svc := application.NewService(store, rot, client, disc, settings)
	stats := application.NewStats(filepath.Join(dir, "stats.json"), false, "UTC")
	svc.Stats = stats
	hist := history.New(filepath.Join(dir, "history.sqlite3"), true, 7, 1000)
	t.Cleanup(hist.Close)

	srv := NewServer(settings, store, rot, client, disc, svc, signer, mgr, stats, hist)
	srv.StaticDir = staticDir
	return srv, dir
}

func TestUnversionedAssetRevalidationAndContentTypes(t *testing.T) {
	srv, _ := newTestServer(t, "")
	h := srv.Handler()
	for name, want := range map[string]string{
		"typeface.woff":  "font/woff",
		"typeface.woff2": "font/woff2",
		"entry.mjs":      "application/javascript; charset=utf-8",
		"legacy.MJS":     "application/javascript; charset=utf-8",
		"data.bin":       "application/octet-stream",
	} {
		if err := os.WriteFile(filepath.Join(srv.StaticDir, "assets", name), []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
		w := uiResponse(h, "GET", "/assets/"+name, http.Header{"If-Modified-Since": {time.Now().UTC().Format(http.TimeFormat)}})
		if w.Code != 200 || w.Body.String() != "fixture" || w.Header().Get("Content-Type") != want {
			t.Errorf("%s: HTTP %d, Content-Type %q", name, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

func TestStaticAssetsAndAccountsSPAAndSessionFingerprint(t *testing.T) {
	srv, _ := newTestServer(t, "secret-pass")
	h := srv.Handler()

	// sessionFingerprint must not panic (previously sliced [:16] of 12-char hash).
	if fp := srv.sessionFingerprint(); len(fp) != 16 {
		t.Fatalf("expected 16-char fingerprint, got %q", fp)
	}

	// Only the content-addressed Vite name can outlive the deployment.
	if err := os.WriteFile(filepath.Join(srv.StaticDir, "assets", "app-A1b2_C3d.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, cache string }{
		{"/assets/app.js", "no-cache"},
		{"/static/assets/app-A1b2_C3d.js", "public, max-age=31536000, immutable"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "console.log") || w.Header().Get("Cache-Control") != tc.cache {
			t.Errorf("%s = %d %q, cache=%q", tc.path, w.Code, w.Body, w.Header().Get("Cache-Control"))
		}
	}

	// Browser refresh on /accounts (Accept: text/html) must serve SPA HTML without 401.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/accounts", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "SPA") {
		t.Fatalf("GET /accounts HTML = %d %q", rec.Code, rec.Body.String())
	}

	// JSON API GET /api/accounts must require auth.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/accounts", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("GET /api/accounts unauthenticated = %d, want 401", rec.Code)
	}
}

func TestAuthSessionRateLimitAndCompatErrorFormat(t *testing.T) {
	srv, _ := newTestServer(t, "correct-pass")
	h := srv.Handler()

	// GET /auth/session rejected with 405.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/session", nil))
	if rec.Code != 405 {
		t.Fatalf("GET /auth/session = %d, want 405", rec.Code)
	}

	// Repeating the same stale password must stay 401 without triggering lockout.
	for i := 0; i < 12; i++ {
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/auth/session", strings.NewReader(`{"password":"same-stale-wrong"}`))
		req.RemoteAddr = "203.0.113.4:5555"
		h.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatalf("stale identical attempt %d: got %d, want 401", i, rec.Code)
		}
	}

	// 10 distinct wrong attempts -> 10th locks out with 429 and 11th must stay 429 even if attacker spoofs X-Forwarded-For.
	for i := 0; i < 10; i++ {
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/auth/session", strings.NewReader(`{"password":"wrong-`+string(rune('0'+i))+`"}`))
		req.RemoteAddr = "203.0.113.5:5555"
		req.Header.Set("X-Forwarded-For", "198.51.100."+string(rune('1'+i)))
		h.ServeHTTP(rec, req)
		want := 401
		if i == 9 {
			want = 429
		}
		if rec.Code != want {
			t.Fatalf("distinct attempt %d: got %d, want %d", i, rec.Code, want)
		}
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/auth/session", strings.NewReader(`{"password":"correct-pass"}`))
	req.RemoteAddr = "203.0.113.5:5555"
	req.Header.Set("X-Forwarded-For", "198.51.100.99")
	h.ServeHTTP(rec, req)
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After after 10 distinct failures (XFF ignored), got %d retry-after=%q", rec.Code, rec.Header().Get("Retry-After"))
	}

	// /v1/messages unauthenticated returns Anthropic error format.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	var claudeErr map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &claudeErr)
	if claudeErr["type"] != "error" {
		t.Fatalf("expected Claude error envelope, got %#v", claudeErr)
	}
}

func TestLogsCursorHistoryProxiesAndConfigContracts(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	h := srv.Handler()
	authReq := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	logging.Clear()
	logging.Info("server", "hello-log-1")
	logging.Info("server", "hello-log-2")

	// History returns Page<LogEntry> with items.
	rec := authReq(http.MethodGet, "/api/logs/history?page=1&page_size=10&category=system", "")
	if rec.Code != 200 {
		t.Fatalf("GET /api/logs/history = %d", rec.Code)
	}
	var histResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &histResp)
	if items, ok := histResp["items"].([]any); !ok || len(items) < 2 {
		t.Fatalf("expected items array in /api/logs/history, got %#v", histResp)
	}

	// DELETE /api/logs?with_cursor=1 returns ring_id, cleared_through, ring_seq.
	rec = authReq(http.MethodDelete, "/api/logs?with_cursor=1", "")
	var delResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &delResp)
	if delResp["ring_id"] == nil || delResp["cleared_through"] == nil || delResp["ring_seq"] == nil {
		t.Fatalf("missing cursor fields on DELETE /api/logs: %#v", delResp)
	}

	// GET /api/proxies returns signer as string, not object.
	rec = authReq(http.MethodGet, "/api/proxies", "")
	var proxyResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &proxyResp)
	if _, ok := proxyResp["signer"].(string); !ok {
		t.Fatalf("expected signer as string, got %T: %#v", proxyResp["signer"], proxyResp["signer"])
	}

	// PUT /config/anti-truncation returns full AntiTruncationConfig + ok:true.
	rec = authReq(http.MethodPut, "/config/anti-truncation", `{"enabled":true,"tool_name":"emit_v2"}`)
	if rec.Code != 200 {
		t.Fatalf("PUT /config/anti-truncation = %d %s", rec.Code, rec.Body.String())
	}
	var atResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &atResp)
	if atResp["ok"] != true || atResp["enabled"] != true || atResp["tool_name"] != "emit_v2" || atResp["variants"] == nil {
		t.Fatalf("unexpected anti-truncation response: %#v", atResp)
	}

	// PUT /api-keys/{id} returns updated ApiKeyItem.
	rec = authReq(http.MethodPut, "/api-keys/"+hashKey("sk-test-key"), `{"name":"Renamed"}`)
	if rec.Code != 200 {
		t.Fatalf("PUT /api-keys = %d %s", rec.Code, rec.Body.String())
	}
	var keyResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &keyResp)
	if keyResp["name"] != "Renamed" || keyResp["id"] != hashKey("sk-test-key") {
		t.Fatalf("unexpected PUT /api-keys response: %#v", keyResp)
	}
}

func TestAccountsSecurityAndRotationNext(t *testing.T) {
	srv, dir := newTestServer(t, "pw")
	h := srv.Handler()
	authReq := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// import-bundle must block arbitrary files outside DataDir.
	rec := authReq(http.MethodPost, "/api/accounts/import-bundle", `{"file_path":"/etc/passwd"}`)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for /etc/passwd import-bundle, got %d", rec.Code)
	}
	// Non-.json inside DataDir must also be rejected.
	badFile := filepath.Join(dir, "secret.txt")
	_ = os.WriteFile(badFile, []byte(`{}`), 0o600)
	rec = authReq(http.MethodPost, "/api/accounts/import-bundle", `{"file_path":"`+badFile+`"}`)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for non-.json import-bundle, got %d", rec.Code)
	}

	// Create two accounts to verify proxy clear, group revision, and POST /rotation/next.
	cid := "ck_group_1"
	_ = srv.Store.Create(accounts.Meta{ID: "acct_a", Name: "A", Enabled: true, CookieID: &cid}, map[string]string{"SAPISID": "1"})
	_ = srv.Store.Create(accounts.Meta{ID: "acct_b", Name: "B", Enabled: true, CookieID: &cid}, map[string]string{"SAPISID": "2"})
	_ = srv.Store.SetActive("acct_a")

	// Set turn: proxy then clear with "".
	rec = authReq(http.MethodPut, "/api/accounts/acct_a/proxy", `{"proxy_url":"turn:u:p@host:3478?transport=tcp"}`)
	if rec.Code != 200 {
		t.Fatalf("set turn proxy failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = authReq(http.MethodPut, "/api/accounts/acct_a/proxy", `{"proxy_url":""}`)
	if rec.Code != 200 {
		t.Fatalf("clear proxy with empty string failed: %d %s", rec.Code, rec.Body.String())
	}
	metaA, _ := srv.Store.Get("acct_a")
	if metaA.ProxyURL != nil {
		t.Fatalf("expected nil ProxyURL after clearing, got %v", *metaA.ProxyURL)
	}

	// POST /rotation/next must switch away from acct_a to acct_b despite sticky bonus.
	rec = authReq(http.MethodPost, "/rotation/next", "")
	if rec.Code != 200 {
		t.Fatalf("POST /rotation/next = %d %s", rec.Code, rec.Body.String())
	}
	if srv.Store.ActiveID() != "acct_b" {
		t.Fatalf("expected active account switched to acct_b, got %q", srv.Store.ActiveID())
	}

	// Group members revision enforcement.
	rec = authReq(http.MethodGet, "/api/accounts/group/ck_group_1/members", "")
	var grp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &grp)
	rev, _ := grp["revision"].(string)
	if rev == "" {
		t.Fatalf("expected non-empty group revision, got %#v", grp)
	}
	rec = authReq(http.MethodDelete, "/api/accounts/group/ck_group_1/members?expected_revision=stale", "")
	if rec.Code != 409 {
		t.Fatalf("expected 409 on stale revision, got %d", rec.Code)
	}
	rec = authReq(http.MethodDelete, "/api/accounts/group/ck_group_1/members?expected_revision="+rev, "")
	if rec.Code != 200 {
		t.Fatalf("expected 200 on matching revision, got %d", rec.Code)
	}
}

func TestResumeDeleteUnblocksFollowerAndAccountsBytes(t *testing.T) {
	srv, _ := newTestServer(t, "")
	reg := srv.resumes
	owner := reg.ownerMAC("tok")
	key := reg.runMAC("11111111-1111-4111-8111-111111111111")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	run, duplicate := reg.create(owner, key, "req_r1", cancel, defaultGrace, nil)
	if duplicate || run == nil {
		t.Fatalf("reg.create failed: run=%v duplicate=%v", run, duplicate)
	}
	run.mu.Lock()
	run.isSSE = true
	run.headersSet = true
	run.status = 200
	run.mu.Unlock()

	if !run.recordWrite(reg, []byte("data: hello\n\n")) {
		t.Fatalf("recordWrite failed")
	}
	reg.mu.Lock()
	if reg.bytes != len("data: hello\n\n") {
		reg.mu.Unlock()
		t.Fatalf("expected reg.bytes accounted, got %d", reg.bytes)
	}
	reg.mu.Unlock()

	done := make(chan struct{})
	rec := httptest.NewRecorder()
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodGet, "/v1/request-resume", nil)
		srv.serveResume(rec, req, run, 0, false)
	}()

	time.Sleep(30 * time.Millisecond)
	reg.mu.Lock()
	reg.retireLocked(run, "cancelled")
	bytesAfter := reg.bytes
	reg.mu.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("serveResume hung after retireLocked (DELETE)")
	}
	if ctx.Err() == nil {
		t.Fatalf("expected producer context cancelled on retireLocked")
	}
	if bytesAfter != 0 {
		t.Fatalf("expected reg.bytes == 0 after retire, got %d", bytesAfter)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("data: hello\n\n")) {
		t.Fatalf("expected buffered SSE event delivered, got %q", rec.Body.String())
	}
}

func TestAPIFixtureRestoresSnapshotDirectory(t *testing.T) {
	outerDir := t.TempDir()
	previous := upstreamdump.Dir()
	upstreamdump.SetDir(outerDir)
	t.Cleanup(func() { upstreamdump.SetDir(previous) })
	t.Run("change logging", func(t *testing.T) {
		srv, dir := newTestServer(t, "fixture-pass")
		req := httptest.NewRequest(http.MethodPut, "/config/logging", strings.NewReader(`{"level":"INFO"}`))
		req.Header.Set("Authorization", "Bearer fixture-pass")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK || upstreamdump.Dir() != filepath.Join(dir, "dump") {
			t.Fatalf("logging update: HTTP %d, dump dir %q", w.Code, upstreamdump.Dir())
		}
	})
	if got := upstreamdump.Dir(); got != outerDir {
		t.Fatalf("next snapshot would reopen a removed directory: got %q, want %q", got, outerDir)
	}
}

func TestAccountGroupChangeChecksOriginalAndKeepsOtherFields(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	if err := srv.Store.Create(accounts.Meta{ID: "row", Group: "Blue", Name: "keep"}, nil); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	put := func(body string, status int) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/accounts/row/group", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer pw")
		h.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s: got %d %s, want %d", body, rec.Code, rec.Body, status)
		}
	}
	put(`{"group":"蓝/绿","expected_group":"Blue"}`, 200)
	put(`{"group":"stale","expected_group":"Blue"}`, 409)
	put(`{"group":"stale","expected_group":""}`, 409)
	put(`{"expected_group":"蓝/绿"}`, 400)
	restored, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if row, ok := restored.Get("row"); !ok || row.Group != "蓝/绿" || row.Name != "keep" {
		t.Fatalf("stale update changed the stored account: %+v", row)
	}
	put(`{"group":""}`, 200) // Legacy writers need not send a condition.
	put(`{"group":"stale","expected_group":"default"}`, 409)
	put(`{"group":"new","expected_group":""}`, 200)
}

func TestConcurrentAccountGroupChangeHasOneWinner(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	if err := srv.Store.Create(accounts.Meta{ID: "row", Group: "initial"}, nil); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	start := make(chan struct{})
	result := make(chan int, 8)
	for _, name := range []string{"A", "B", "C", "D", "E", "F", "G", "H"} {
		go func() {
			rec := httptest.NewRecorder()
			body := `{"expected_group":"initial","group":"` + name + `"}`
			req := httptest.NewRequest(http.MethodPut, "/api/accounts/row/group", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer pw")
			<-start
			h.ServeHTTP(rec, req)
			result <- rec.Code
		}()
	}
	close(start)
	counts := map[int]int{}
	for range cap(result) {
		counts[<-result]++
	}
	if counts[200] != 1 || counts[409] != 7 {
		t.Fatalf("concurrent moves from one source: %v", counts)
	}
}

func TestMemoryReportSeparatesOverrideFromReservations(t *testing.T) {
	s, _ := newTestServer(t, "")
	t.Setenv("AISTUDIO_MEMORY_BUDGET_MB", " +384 ")
	limit := s.Settings.InflightMemoryBytes
	if !s.Memory.Reserve(200) || s.Memory.Reserve(limit) {
		t.Fatal("expected the second reservation to exceed the original limit")
	}
	code, got := settingsCall(t, s.Handler(), "GET", "/memory", "", "sk-test-key")
	if code != 200 || got["budget_mb"] != 384.0 || got["inflight_memory_bytes"] != float64(limit) ||
		got["inflight_memory_used_bytes"] != 200.0 || got["inflight_memory_rejections"] != 1.0 {
		t.Fatalf("memory report: %d %v", code, got)
	}
}

func TestLoggingOverrideReceipt(t *testing.T) {
	defer logging.SetLevel(logging.Level())
	srv, _ := newTestServer(t, "pw")
	h := srv.Handler()
	t.Setenv("DEBUG", "")
	t.Setenv("AISTUDIO_DEBUG", " Dump ")
	t.Setenv("AISTUDIO_DUMP_REQUESTS", "off")
	t.Setenv("AISTUDIO_DUMP_FILE", "false")
	t.Setenv("AISTUDIO_DUMP_TO_FILE", "on")
	t.Setenv("AISTUDIO_UPSTREAM_SNAPSHOT_KEEP", "invalid")
	check := func(method, path, body, level string, debug, requests bool) {
		t.Helper()
		code, got := settingsCall(t, h, method, path, body, "pw")
		if code != 200 || got["log_level"] != level ||
			got["debug_env_active"] != debug || got["dump_requests"] != requests ||
			got["dump_to_file"] != false || got["upstream_snapshot_keep"] != float64(0) {
			t.Fatalf("%s %s returned inconsistent logging settings (HTTP %d)", method, path, code)
		}
	}
	check("PUT", "/config/logging", `{"level":" warn ","dump_requests":true,"upstream_snapshot_keep":0}`, "DEBUG", true, true)
	check("GET", "/config", "", "DEBUG", true, true)
	t.Setenv("DEBUG", "off")
	check("GET", "/config", "", "WARNING", false, false)
	t.Setenv("AISTUDIO_DUMP_REQUESTS", "unknown")
	check("GET", "/config", "", "WARNING", false, true)
}
