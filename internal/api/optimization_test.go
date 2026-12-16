package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
)

func TestWave1KeepaliveSSRFAuthAndPayloadMasking(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	h := srv.Handler()

	// 1. PUT /config/keepalive blocks private when allow_private=false and ALWAYS blocks metadata/link-local even when allow_private=true.
	req := httptest.NewRequest(http.MethodPut, "/config/keepalive", strings.NewReader(`{"url":"http://127.0.0.1:8080/healthz","interval":60,"allow_private":false}`))
	req.Header.Set("Authorization", "Bearer pw")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for loopback when allow_private=false, got %d %s", rec.Code, rec.Body.String())
	}

	for _, meta := range []string{"http://169.254.169.254/latest/meta-data", "http://metadata.goog/computeMetadata/v1", "http://metadata.google.internal/"} {
		req = httptest.NewRequest(http.MethodPut, "/config/keepalive", strings.NewReader(`{"url":"`+meta+`","interval":60,"allow_private":true}`))
		req.Header.Set("Authorization", "Bearer pw")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Fatalf("expected 400 for metadata target %s even with allow_private=true, got %d %s", meta, rec.Code, rec.Body.String())
		}
	}

	req = httptest.NewRequest(http.MethodPut, "/config/keepalive", strings.NewReader(`{"url":"http://127.0.0.1:8080/healthz","interval":60,"allow_private":true}`))
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 for loopback when allow_private=true, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Payload persistence redacts secrets on read AND gates capture on dump_to_file.
	srv.History.Finish(history.Record{
		RequestID:  "req_legacy_secret",
		StartedAt:  float64(time.Now().Unix()),
		Result:     "success",
		ClientBody: `{"api_key":"legacy-secret-123","prompt":"hello"}`,
	})
	req = httptest.NewRequest(http.MethodGet, "/api/requests/req_legacy_secret/payload", nil)
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "legacy-secret-123") {
		t.Fatalf("legacy secret leaked in payload endpoint: %d %s", rec.Code, rec.Body.String())
	}

	// Default dump_to_file=false must NOT persist or allow downloading client raw request.
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"nonexistent","api_key":"req-secret-off","messages":[{"role":"user","content":"private prompt when off"}]}`))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	offID := rec.Header().Get("x-request-id")
	if offID == "" {
		t.Fatalf("expected x-request-id on model response")
	}
	offRec, found := srv.History.Get(offID)
	if !found {
		t.Fatalf("expected metadata record %s in history", offID)
	}
	if len(offRec.Payload) != 0 || offRec.ClientBody != "" || len(offRec.ClientHeaders) != 0 || offRec.ClientHTTPVersion != "" || offRec.ClientBodyBytes != 0 {
		t.Fatalf("client raw request persisted while dump_to_file=false: payload=%q body=%q headers=%v bytes=%d",
			string(offRec.Payload), offRec.ClientBody, offRec.ClientHeaders, offRec.ClientBodyBytes)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/requests/"+offID+"/payload?preview=true", nil)
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"available":false`) {
		t.Fatalf("expected available=false when dump_to_file=false, got %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/api/requests/"+offID+"/payload?download=true", nil)
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("expected 404 on payload download when dump_to_file=false, got %d %s", rec.Code, rec.Body.String())
	}

	// Enabling dump_to_file live via PUT /config/logging captures & redacts subsequent requests.
	req = httptest.NewRequest(http.MethodPut, "/config/logging", strings.NewReader(`{"dump_to_file":true}`))
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"dump_to_file":true`) {
		t.Fatalf("PUT /config/logging dump_to_file=true failed: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"nonexistent","api_key":"req-secret-abc","messages":[{"role":"user","content":"Bearer topsecret-tok visible-prompt"}]}`))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	onID := rec.Header().Get("x-request-id")
	onRec, found := srv.History.Get(onID)
	if !found || (len(onRec.Payload) == 0 && onRec.ClientBody == "") {
		t.Fatalf("expected captured client payload when dump_to_file=true: found=%v rec=%+v", found, onRec)
	}
	if strings.Contains(string(onRec.Payload)+onRec.ClientBody, "req-secret-abc") ||
		strings.Contains(string(onRec.Payload)+onRec.ClientBody, "topsecret-tok") {
		t.Fatalf("unredacted secret persisted in history record: payload=%s body=%s", string(onRec.Payload), onRec.ClientBody)
	}
	if !strings.Contains(string(onRec.Payload)+onRec.ClientBody, "visible-prompt") {
		t.Fatalf("expected non-secret prompt text preserved when dump_to_file=true: payload=%s body=%s", string(onRec.Payload), onRec.ClientBody)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/requests/"+onID+"/payload?download=true", nil)
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Disposition"), onID+".client.json") ||
		strings.Contains(rec.Body.String(), "req-secret-abc") || !strings.Contains(rec.Body.String(), "visible-prompt") {
		t.Fatalf("expected redacted downloadable capture when dump_to_file=true, got %d hdr=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}

	// Disabling dump_to_file live stops capturing subsequent requests while keeping earlier captures readable.
	req = httptest.NewRequest(http.MethodPut, "/config/logging", strings.NewReader(`{"dump_to_file":false}`))
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"dump_to_file":false`) {
		t.Fatalf("PUT /config/logging dump_to_file=false failed: %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"nonexistent","messages":[{"role":"user","content":"after-disable-secret"}]}`))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	afterOffID := rec.Header().Get("x-request-id")
	req = httptest.NewRequest(http.MethodGet, "/api/requests/"+afterOffID+"/payload?download=true", nil)
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("expected 404 after disabling dump_to_file, got %d %s", rec.Code, rec.Body.String())
	}
	// Earlier captured request remains downloadable.
	req = httptest.NewRequest(http.MethodGet, "/api/requests/"+onID+"/payload?download=true", nil)
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected earlier captured record to remain downloadable, got %d %s", rec.Code, rec.Body.String())
	}

	// Env override AISTUDIO_DUMP_FILE=0 blocks capture even if YAML has dump_to_file=true.
	req = httptest.NewRequest(http.MethodPut, "/config/logging", strings.NewReader(`{"dump_to_file":true}`))
	req.Header.Set("Authorization", "Bearer pw")
	h.ServeHTTP(httptest.NewRecorder(), req)
	t.Setenv("AISTUDIO_DUMP_FILE", "0")
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"nonexistent","messages":[{"role":"user","content":"env-blocked-prompt"}]}`))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	envOffID := rec.Header().Get("x-request-id")
	req = httptest.NewRequest(http.MethodGet, "/api/requests/"+envOffID+"/payload?download=true", nil)
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("expected AISTUDIO_DUMP_FILE=0 to block raw capture, got %d %s", rec.Code, rec.Body.String())
	}
	t.Setenv("AISTUDIO_DUMP_FILE", "")
	// Export must never contain prompts from requests sent while dump_to_file was off.
	req = httptest.NewRequest(http.MethodGet, "/api/requests/export?items_only=true", nil)
	req.Header.Set("Authorization", "Bearer pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "private prompt when off") || strings.Contains(rec.Body.String(), "env-blocked-prompt") {
		t.Fatalf("unsaved client prompt leaked in history export: %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPut, "/config/logging", strings.NewReader(`{"dump_to_file":false}`))
	req.Header.Set("Authorization", "Bearer pw")
	h.ServeHTTP(httptest.NewRecorder(), req)

	// 3. API-key-only deployment: POST /auth/session trims whitespace, returns expires_at: null, and allows /detect-email.
	srvKeyOnly, _ := newTestServer(t, "")
	srvKeyOnly.Settings.AllowNoAuth = false
	srvKeyOnly.Settings.APIKeys = map[string]struct{}{"sk-key-only": {}}
	h2 := srvKeyOnly.Handler()

	req = httptest.NewRequest(http.MethodPost, "/auth/session", strings.NewReader(`{"password":"  sk-key-only  "}`))
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 on trimmed api_key session login, got %d %s", rec.Code, rec.Body.String())
	}
	var sessResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &sessResp); err != nil {
		t.Fatalf("unmarshal session response: %v", err)
	}
	if _, hasExpires := sessResp["expires_at"]; !hasExpires || sessResp["expires_at"] != nil || sessResp["mode"] != "api_key" {
		t.Fatalf("expected explicit expires_at: null for api_key mode, got %#v", sessResp)
	}

	req = httptest.NewRequest(http.MethodPost, "/accounts/missing/detect-email", nil)
	req.Header.Set("Authorization", "Bearer sk-key-only")
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)
	if rec.Code == 403 {
		t.Fatalf("expected /detect-email not to be blocked by 403 sensitiveWrite under api_key session, got %d %s", rec.Code, rec.Body.String())
	}

	_ = config.Read()
}

func TestWave2AccountsRotatorLogsThinkingAndResume(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	h := srv.Handler()
	authedReq := func(method, target, body string) *http.Request {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, target, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, target, nil)
		}
		r.Header.Set("Authorization", "Bearer pw")
		return r
	}

	// 1. Browser cookie export array + structured bundle import + CookieID propagation.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPost, "/accounts/import-bundle", `{
		"accounts": [{
			"name": "Bundle User",
			"authUser": "2",
			"g1Tier": "pro",
			"cookie_id": "ck_custom_bundle",
			"enabled": false,
			"cookies": [{"name":"SID","value":"s1"},{"name":"HSID","value":"h1"}]
		}]
	}`))
	if rec.Code != 200 {
		t.Fatalf("import-bundle status=%d body=%s", rec.Code, rec.Body.String())
	}
	accs := srv.Store.List()
	if len(accs) == 0 {
		t.Fatal("expected imported account")
	}
	accID := accs[len(accs)-1].ID
	if accs[len(accs)-1].Tier != "Pro" || accs[len(accs)-1].AuthUser != "2" || accounts.EffectiveCookieGroupID(accs[len(accs)-1]) != "ck_custom_bundle" {
		t.Fatalf("unexpected imported meta: %+v", accs[len(accs)-1])
	}

	// 2. Trimmed account name via PUT /accounts/{id}.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPut, "/accounts/"+accID, `{"name":"  Trimmed User  "}`))
	if rec.Code != 200 {
		t.Fatalf("PUT /accounts/{id} status=%d %s", rec.Code, rec.Body.String())
	}
	if updated, ok := srv.Store.Get(accID); !ok || updated.Name != "Trimmed User" {
		t.Fatalf("expected trimmed name, got %+v (ok=%v)", updated, ok)
	}

	// 3. Case-insensitive PUT /accounts/{id}/tier and invalid rejection.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPut, "/accounts/"+accID+"/tier", `{"tier":"ultra_20x"}`))
	if rec.Code != 200 {
		t.Fatalf("PUT /tier ultra_20x status=%d %s", rec.Code, rec.Body.String())
	}
	if updated, _ := srv.Store.Get(accID); updated.Tier != "Ultra_20X" {
		t.Fatalf("canonical tier = %q, want Ultra_20X", updated.Tier)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPut, "/accounts/"+accID+"/tier", `{"tier":"invalid"}`))
	if rec.Code != 400 {
		t.Fatalf("expected 400 for invalid tier, got %d", rec.Code)
	}

	// 4. Fail-soft POST /accounts/{id}/detect-email with non-core cookies returns 200.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPost, "/accounts/"+accID+"/detect-email", ""))
	if rec.Code != 200 {
		t.Fatalf("expected fail-soft 200 on detect-email, got %d %s", rec.Code, rec.Body.String())
	}

	// 5. GET /rotation/accounts returns direct map & POST /rotation/next never clears cooldowns.
	_ = srv.Store.Create(accounts.Meta{ID: "cool_acc", Name: "Cool", Tier: "Free", Enabled: true}, map[string]string{"SID": "s"})
	srv.Rotator.RecordRateLimited("cool_acc", "")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodGet, "/rotation/accounts", ""))
	if rec.Code != 200 {
		t.Fatalf("GET /rotation/accounts status=%d %s", rec.Code, rec.Body.String())
	}
	var rotAccs map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rotAccs); err != nil {
		t.Fatalf("expected direct map from /rotation/accounts: %v body=%s", err, rec.Body.String())
	}
	if _, ok := rotAccs["cool_acc"]; !ok {
		t.Fatalf("missing cool_acc in direct map: %#v", rotAccs)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPost, "/rotation/next", ""))
	if rec.Code == 200 {
		t.Fatalf("expected POST /rotation/next to reject when all accounts cooling, got 200 %s", rec.Body.String())
	}
	if srv.Rotator.IsAccountAvailable("cool_acc", "") {
		t.Fatal("POST /rotation/next must not clear cooldowns")
	}

	// 6. Legacy DELETE /accounts/group/{id} and 404 on empty group GET.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodDelete, "/accounts/group/ck_custom_bundle", ""))
	if rec.Code != 200 {
		t.Fatalf("DELETE /accounts/group status=%d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodGet, "/accounts/group/ck_custom_bundle", ""))
	if rec.Code != 404 {
		t.Fatalf("expected 404 for empty group, got %d %s", rec.Code, rec.Body.String())
	}

	// 7. POST /api/proxies/test returns 3 checks (DNS 解析, 代理连通, 出口 IP).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPost, "/api/proxies/test", `{"proxy_url":"http://127.0.0.1:1"}`))
	if rec.Code != 200 {
		t.Fatalf("POST /api/proxies/test status=%d %s", rec.Code, rec.Body.String())
	}
	var proxyRes struct {
		Checks []map[string]any `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &proxyRes); err != nil || len(proxyRes.Checks) != 3 {
		t.Fatalf("expected 3 checks from /api/proxies/test, got %d (%v) %s", len(proxyRes.Checks), err, rec.Body.String())
	}

	// 8. GET /api/logs defaults empty category to "model" and with_cursor=0 omits next_seq.
	logging.WithContext("INFO", "model", "req_w2", "gemini-2.5-pro", "acc1", "wave2 model log")
	logging.Info("system", "wave2 system log")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodGet, "/api/logs?with_cursor=0", ""))
	if rec.Code != 200 {
		t.Fatalf("GET /api/logs status=%d %s", rec.Code, rec.Body.String())
	}
	var logsRes map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &logsRes); err != nil {
		t.Fatalf("unmarshal /api/logs: %v", err)
	}
	if _, hasCursor := logsRes["next_seq"]; hasCursor {
		t.Fatalf("with_cursor=0 should omit next_seq, got %#v", logsRes)
	}
	if strings.Contains(rec.Body.String(), "wave2 system log") {
		t.Fatalf("empty category should filter to model logs only: %s", rec.Body.String())
	}

	// 9. GET/PUT /config/thinking-levels: default -> effectiveLevel:null, locked:null ignored, invalid level -> 400.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodGet, "/config/thinking-levels", ""))
	if rec.Code != 200 {
		t.Fatalf("GET /config/thinking-levels status=%d %s", rec.Code, rec.Body.String())
	}
	var tlRes struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tlRes); err != nil {
		t.Fatalf("unmarshal thinking-levels: %v", err)
	}
	for _, m := range tlRes.Models {
		if m["level"] == "default" && m["effectiveLevel"] != nil {
			t.Fatalf("expected effectiveLevel=nil when level=default, got %#v", m)
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPut, "/config/thinking-levels", `{"models":[{"model":"gemini-flash-latest","level":"bogus"}]}`))
	if rec.Code != 400 {
		t.Fatalf("expected 400 for invalid thinking level, got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPut, "/config/thinking-levels", `{"models":[{"model":"gemini-flash-latest","level":"VERY_HIGH"}]}`))
	if rec.Code != 400 {
		t.Fatalf("expected 400 for unsupported thinking level on gemini-flash-latest, got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPut, "/config/thinking-levels", `{"models":[{"model":"gemini-flash-latest","locked":true}]}`))
	if rec.Code != 200 {
		t.Fatalf("expected 200 locking thinking level, got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(http.MethodPut, "/config/thinking-levels", `{"models":[{"model":"gemini-flash-latest","locked":null}]}`))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"locked":true`) {
		t.Fatalf("expected locked:null to keep existing lock, got %d %s", rec.Code, rec.Body.String())
	}

	// 10. Resume checks: attach_has_body, attach_limit, pending/unactivated discard, and grace=0 fallback.
	const runKey = "31000000-0000-4000-8000-000000000099"
	postReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	postReq.Header.Set("Authorization", "Bearer sk-test-key")
	postReq.Header.Set("X-AIStudio-Run-Key", runKey)
	rw, prodCtx, status := srv.beginResumeRun(httptest.NewRecorder(), postReq, context.Background(), "req_pending_check", time.Now())
	if rw == nil || status != 0 {
		t.Fatalf("beginResumeRun failed: status=%d", status)
	}
	// GET while pre-activation should return 409 run_pending.
	getReq := httptest.NewRequest(http.MethodGet, "/v1/request-resume", nil)
	getReq.Header.Set("Authorization", "Bearer sk-test-key")
	getReq.Header.Set("X-AIStudio-Run-Key", runKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, getReq)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"run_pending"`) {
		t.Fatalf("expected 409 run_pending, got %d %s", rec.Code, rec.Body.String())
	}
	// attach_has_body -> 400.
	bodyGet := httptest.NewRequest(http.MethodGet, "/v1/request-resume", strings.NewReader("x"))
	bodyGet.Header = getReq.Header.Clone()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, bodyGet)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"attach_has_body"`) {
		t.Fatalf("expected 400 attach_has_body, got %d %s", rec.Code, rec.Body.String())
	}
	// attach_limit -> 429.
	owner := srv.resumes.ownerMAC("sk-test-key")
	for i := 0; i < resumeOwnerRuns; i++ {
		if !srv.resumes.beginAttachCheck(owner) {
			t.Fatalf("unexpected attach cap at %d", i)
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, getReq.Clone(context.Background()))
	for i := 0; i < resumeOwnerRuns; i++ {
		srv.resumes.endAttachCheck(owner)
	}
	if rec.Code != 429 || !strings.Contains(rec.Body.String(), `"attach_limit"`) {
		t.Fatalf("expected 429 attach_limit, got %d %s", rec.Code, rec.Body.String())
	}
	// Rejecting unactivated validation 400 discards run cleanly.
	rejectResume(prodCtx)
	rw.WriteHeader(http.StatusBadRequest)
	srv.endResumeRun(rw)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, getReq.Clone(context.Background()))
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), `"run_not_found"`) {
		t.Fatalf("expected discarded validation run -> 404 run_not_found, got %d %s", rec.Code, rec.Body.String())
	}

	// grace == 0 falls through cleanly when key is malformed or auth is absent.
	if err := config.Update(func(doc map[string]any) error {
		doc["network"] = map[string]any{"disconnect_grace_seconds": 0}
		return nil
	}); err != nil {
		t.Fatalf("config.Update: %v", err)
	}
	badKeyPost := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	badKeyPost.Header.Set("X-AIStudio-Run-Key", "not-a-uuid")
	if !srv.checkResumePost(httptest.NewRecorder(), badKeyPost, "") {
		t.Fatal("expected checkResumePost to fall through cleanly when grace=0")
	}
	if rwZero, _, stZero := srv.beginResumeRun(httptest.NewRecorder(), badKeyPost, context.Background(), "req_zero", time.Now()); rwZero != nil || stZero != 0 {
		t.Fatalf("expected beginResumeRun fallback (nil, nil, 0) when grace=0, got status=%d", stZero)
	}
}

func TestWave3CCluster2CompatRoutesAndModelPagination(t *testing.T) {
	srv, _ := newTestServer(t, "admin-secret")
	h := srv.Handler()

	// 1. POST /v1/messages with thread.type=create returns 400 thread_unsupported_request before resume/upstream.
	clReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4","thread":{"type":"create"},"messages":[{"role":"user","content":"hi"}]}`))
	clReq.Header.Set("x-api-key", "sk-test-key")
	clRec := httptest.NewRecorder()
	h.ServeHTTP(clRec, clReq)
	if clRec.Code != 400 || !strings.Contains(clRec.Body.String(), "thread_unsupported_request") {
		t.Fatalf("expected 400 thread_unsupported_request, got %d %s", clRec.Code, clRec.Body.String())
	}

	// 2. /v1beta/models skips media models for anti-truncation variants and appends variants after base models.
	models := srv.Discovery.ListModelsResponse()
	var textModel, mediaModel string
	for _, m := range models {
		id := strings.TrimPrefix(fmt.Sprint(m["name"]), "models/")
		info := srv.Discovery.GetCachedModelInfo(id)
		if info == nil {
			continue
		}
		if img, _ := info["is_image_model"].(bool); img && mediaModel == "" {
			mediaModel = id
		} else if textModel == "" && !strings.Contains(id, "image") && !strings.Contains(id, "tts") {
			if !strings.Contains(id, "veo") && !strings.Contains(id, "lyria") {
				textModel = id
			}
		}
	}
	if textModel != "" && mediaModel != "" {
		if err := config.Update(func(doc map[string]any) error {
			doc["anti_truncation"] = map[string]any{
				"enabled": true,
				"model_variants": map[string]any{
					"enabled": true,
					"models":  []string{textModel, mediaModel},
				},
			}
			return nil
		}); err != nil {
			t.Fatalf("config.Update: %v", err)
		}
		defer func() {
			_ = config.Update(func(doc map[string]any) error {
				delete(doc, "anti_truncation")
				return nil
			})
		}()
		listReq := httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
		listReq.Header.Set("x-goog-api-key", "sk-test-key")
		listRec := httptest.NewRecorder()
		h.ServeHTTP(listRec, listReq)
		if listRec.Code != 200 {
			t.Fatalf("list models = %d %s", listRec.Code, listRec.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(listRec.Body.Bytes(), &body)
		listed, _ := body["models"].([]any)
		var names []string
		for _, entry := range listed {
			if m, ok := entry.(map[string]any); ok {
				names = append(names, fmt.Sprint(m["name"]))
			}
		}
		joined := strings.Join(names, ",")
		if !strings.Contains(joined, "models/"+textModel+application.StreamVariantSuffix) || !strings.Contains(joined, "models/"+textModel+application.BufferVariantSuffix) {
			t.Fatalf("expected text model variants in %v", names)
		}
		if strings.Contains(joined, mediaModel+application.StreamVariantSuffix) || strings.Contains(joined, mediaModel+application.BufferVariantSuffix) {
			t.Fatalf("expected media model %q to be excluded from variants: %v", mediaModel, names)
		}
	}

	// 3. Out-of-bounds pageToken & structured v1 token verification.
	oobReq := httptest.NewRequest(http.MethodGet, "/v1beta/models?pageSize=2&pageToken=99999", nil)
	oobReq.Header.Set("x-goog-api-key", "sk-test-key")
	oobRec := httptest.NewRecorder()
	h.ServeHTTP(oobRec, oobReq)
	if oobRec.Code != 400 {
		t.Fatalf("expected 400 for out-of-bounds pageToken, got %d %s", oobRec.Code, oobRec.Body.String())
	}

	badFPReq := httptest.NewRequest(http.MethodGet, "/v1beta/models?pageSize=2&pageToken=v1.2.2."+strings.Repeat("0", 32), nil)
	badFPReq.Header.Set("x-goog-api-key", "sk-test-key")
	badFPRec := httptest.NewRecorder()
	h.ServeHTTP(badFPRec, badFPReq)
	if badFPRec.Code != 400 {
		t.Fatalf("expected 400 for catalog fingerprint mismatch, got %d %s", badFPRec.Code, badFPRec.Body.String())
	}
}

func TestWave3DPreBodyFailureRecordedWithZeroAttempts(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	srv.Settings.MaxRequestBytes = 32
	h := srv.Handler()

	// 1. Oversized request body triggers 413 before upstream dispatch and is persisted in history with attempt_count=0.
	bigBody := fmt.Sprintf(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"%s"}]}`, strings.Repeat("x", 128))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bigBody))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 413 {
		t.Fatalf("expected 413 on oversized request, got %d %s", rec.Code, rec.Body.String())
	}

	page := historyV2Request(h, "/api/requests?summary=true", "pw")
	var result struct {
		Total int `json:"total"`
		Items []struct {
			StatusCode   int    `json:"status_code"`
			Result       string `json:"result"`
			AttemptCount *int   `json:"attempt_count"`
		} `json:"items"`
	}
	if err := json.Unmarshal(page.Body.Bytes(), &result); err != nil || page.Code != 200 || result.Total != 1 || len(result.Items) != 1 {
		t.Fatalf("history summary: status=%d total=%d len=%d err=%v", page.Code, result.Total, len(result.Items), err)
	}
	summary := result.Items[0]
	if summary.StatusCode != 413 || summary.Result != "error" || summary.AttemptCount == nil || *summary.AttemptCount != 0 {
		t.Fatalf("unexpected pre-body history summary: %s", page.Body.Bytes())
	}
}
