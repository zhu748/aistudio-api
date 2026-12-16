package api

import (
	"bufio"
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
	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"
)

func TestWebSessionsHashedPersistencePasswordInvalidationAndLogout(t *testing.T) {
	srv, dir := newTestServer(t, "secret-v1")
	h := srv.Handler()

	// 1. Login via POST /auth/session.
	loginReq := httptest.NewRequest(http.MethodPost, "/auth/session", strings.NewReader(`{"password":"secret-v1"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != 200 {
		t.Fatalf("POST /auth/session = %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginBody map[string]any
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginBody)
	tok, _ := loginBody["token"].(string)
	if tok == "" {
		t.Fatalf("expected non-empty session token, got %#v", loginBody)
	}

	// 2. Persisted web_sessions.json must NOT contain the plaintext token.
	rawSessions, err := os.ReadFile(filepath.Join(dir, "web_sessions.json"))
	if err != nil {
		t.Fatalf("read web_sessions.json: %v", err)
	}
	if strings.Contains(string(rawSessions), tok) {
		t.Fatalf("web_sessions.json must store hashed tokens, not plaintext token")
	}

	// 3. Reload sessions with same password -> token remains valid (204 No Content).
	srv.mu.Lock()
	srv.sessions = map[string]time.Time{}
	srv.mu.Unlock()
	srv.loadSessions()
	verifyReq := httptest.NewRequest(http.MethodGet, "/auth/verify", nil)
	verifyReq.Header.Set("Authorization", "Bearer "+tok)
	verifyRec := httptest.NewRecorder()
	h.ServeHTTP(verifyRec, verifyReq)
	if verifyRec.Code != 204 {
		t.Fatalf("verify reloaded session = %d, want 204", verifyRec.Code)
	}

	// 4. DELETE /auth/session revokes the session token immediately.
	delReq := httptest.NewRequest(http.MethodDelete, "/auth/session", nil)
	delReq.Header.Set("Authorization", "Bearer "+tok)
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != 204 {
		t.Fatalf("DELETE /auth/session = %d, want 204", delRec.Code)
	}
	verifyAfter := httptest.NewRequest(http.MethodGet, "/auth/verify", nil)
	verifyAfter.Header.Set("Authorization", "Bearer "+tok)
	verifyAfterRec := httptest.NewRecorder()
	h.ServeHTTP(verifyAfterRec, verifyAfter)
	if verifyAfterRec.Code != 401 {
		t.Fatalf("verify after DELETE /auth/session = %d, want 401", verifyAfterRec.Code)
	}

	// 5. Mint a fresh session, change WebPassword, and verify old session is invalidated.
	loginReq2 := httptest.NewRequest(http.MethodPost, "/auth/session", strings.NewReader(`{"password":"secret-v1"}`))
	loginReq2.Header.Set("Content-Type", "application/json")
	loginRec2 := httptest.NewRecorder()
	h.ServeHTTP(loginRec2, loginReq2)
	var loginBody2 map[string]any
	_ = json.Unmarshal(loginRec2.Body.Bytes(), &loginBody2)
	tok2, _ := loginBody2["token"].(string)

	srv.Settings.WebPassword = "secret-v2"
	verifyPwdChange := httptest.NewRequest(http.MethodGet, "/auth/verify", nil)
	verifyPwdChange.Header.Set("Authorization", "Bearer "+tok2)
	verifyPwdChangeRec := httptest.NewRecorder()
	h.ServeHTTP(verifyPwdChangeRec, verifyPwdChange)
	if verifyPwdChangeRec.Code != 401 {
		t.Fatalf("verify after password change = %d, want 401", verifyPwdChangeRec.Code)
	}
}

func TestPanicRecoveryFinalizesHistoryAndReturns500(t *testing.T) {
	srv, _ := newTestServer(t, "admin-pw")
	handler := srv.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("synthetic test panic")
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-test-key")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != 500 {
		t.Fatalf("panic status = %d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	active := srv.History.Active()
	if len(active) != 0 {
		t.Fatalf("expected 0 active history rows after panic recovery, got %d", len(active))
	}
	rows, total, err := srv.History.QueryPage(t.Context(), 1, 10, history.QueryFilters{})
	if err != nil || total != 1 || len(rows) != 1 || rows[0].StatusCode != 500 || rows[0].Result != "error" {
		t.Fatalf("expected finalized error history row, got total=%d rows=%#v err=%v", total, rows, err)
	}
}

func TestCookieGroupFullHashAndExpectedRevisionDelete(t *testing.T) {
	srv, _ := newTestServer(t, "admin-pw")
	cid := "ck_test_group"
	if err := srv.Store.Create(accounts.Meta{
		ID: "acc-g1", Name: "acc-g1", Group: "g", Tier: "Free", AuthUser: "0", Enabled: true, CookieID: &cid,
	}, map[string]string{"SID": "sid-group-1", "HSID": "h1"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	h := srv.Handler()
	auth := "Bearer admin-pw"

	// GET group members returns 64-char SHA-256 revision.
	listReq := httptest.NewRequest(http.MethodGet, "/api/accounts/group/"+cid+"/members", nil)
	listReq.Header.Set("Authorization", auth)
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, listReq)
	if listRec.Code != 200 {
		t.Fatalf("GET group members = %d %s", listRec.Code, listRec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(listRec.Body.Bytes(), &payload)
	rev, _ := payload["revision"].(string)
	if len(rev) != 64 {
		t.Fatalf("cookieGroupSnapshot revision length = %d, want 64 (%q)", len(rev), rev)
	}

	// DELETE without expected_revision must fail with 400.
	badDel := httptest.NewRequest(http.MethodDelete, "/api/accounts/group/"+cid+"/members", nil)
	badDel.Header.Set("Authorization", auth)
	badDelRec := httptest.NewRecorder()
	h.ServeHTTP(badDelRec, badDel)
	if badDelRec.Code != 400 {
		t.Fatalf("DELETE without expected_revision = %d, want 400", badDelRec.Code)
	}

	// DELETE with wrong sub-path must fail with 404.
	wrongPath := httptest.NewRequest(http.MethodDelete, "/api/accounts/group/"+cid+"/other?expected_revision="+rev, nil)
	wrongPath.Header.Set("Authorization", auth)
	wrongPathRec := httptest.NewRecorder()
	h.ServeHTTP(wrongPathRec, wrongPath)
	if wrongPathRec.Code != 404 {
		t.Fatalf("DELETE wrong subpath = %d, want 404", wrongPathRec.Code)
	}

	// DELETE with valid expected_revision succeeds.
	okDel := httptest.NewRequest(http.MethodDelete, "/api/accounts/group/"+cid+"/members?expected_revision="+rev, nil)
	okDel.Header.Set("Authorization", auth)
	okDelRec := httptest.NewRecorder()
	h.ServeHTTP(okDelRec, okDel)
	if okDelRec.Code != 200 {
		t.Fatalf("DELETE with valid expected_revision = %d %s", okDelRec.Code, okDelRec.Body.String())
	}
}

func TestImportBundleFiveShapesAndEmpty400(t *testing.T) {
	srv, _ := newTestServer(t, "admin-pw")
	h := srv.Handler()
	auth := "Bearer admin-pw"

	shapes := []struct {
		name    string
		content string
	}{
		{"raw_array", `[{"name":"s1","group":"prod","notes":"n1","enabled":false,"cookies":{"SID":"sid1","HSID":"h1"}}]`},
		{"accounts_array", `{"accounts":[{"name":"s2","cookies":{"SID":"sid2","HSID":"h2"}}]}`},
		{"accounts_map", `{"accounts":{"acct_map_s3":{"name":"s3","cookies":{"SID":"sid3","HSID":"h3"}}}}`},
		{"single_account", `{"name":"s4","cookies":{"SID":"sid4","HSID":"h4"}}`},
		{"top_map", `{"acct_top_s5":{"name":"s5","cookies":{"SID":"sid5","HSID":"h5"}}}`},
	}
	for _, tc := range shapes {
		envelope, _ := json.Marshal(map[string]string{"content": tc.content})
		req := httptest.NewRequest(http.MethodPost, "/api/accounts/import-bundle", bytes.NewReader(envelope))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("shape %s failed: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if int(out["imported_count"].(float64)) != 1 {
			t.Fatalf("shape %s imported_count=%v, want 1", tc.name, out["imported_count"])
		}
	}

	// Verify group/notes/enabled preserved on s1.
	var foundS1 bool
	for _, a := range srv.Store.List() {
		if a.Name == "s1" {
			foundS1 = true
			if a.Group != "prod" || a.Notes != "n1" || a.Enabled {
				t.Fatalf("s1 metadata not preserved: %+v", a)
			}
		}
	}
	if !foundS1 {
		t.Fatalf("expected s1 account to be imported")
	}

	// Empty accounts bundle must return 400.
	emptyReq := httptest.NewRequest(http.MethodPost, "/api/accounts/import-bundle", strings.NewReader(`{"accounts":[]}`))
	emptyReq.Header.Set("Content-Type", "application/json")
	emptyReq.Header.Set("Authorization", auth)
	emptyRec := httptest.NewRecorder()
	h.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != 400 {
		t.Fatalf("empty import-bundle = %d, want 400", emptyRec.Code)
	}
}

func TestStatsPerModelAccountBreakdownAndThinkingLevelsAndUpstreamMiss(t *testing.T) {
	srv, _ := newTestServer(t, "admin-pw")
	if err := srv.Store.Create(accounts.Meta{
		ID: "acc-s1", Name: "acc-s1", Group: "default", Tier: "Pro", AuthUser: "0", Enabled: true,
	}, map[string]string{"SID": "s1"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	srv.Rotator.RecordOutcome("acc-s1", "gemini-3.7-flash", true, map[string]any{"totalTokenCount": 100})
	srv.Stats.Record("gemini-3.7-flash", "success", map[string]any{"totalTokenCount": 100, "promptTokenCount": 60, "candidatesTokenCount": 40}, "STOP")

	h := srv.Handler()
	auth := "Bearer admin-pw"

	// 1. /stats includes per-model account_breakdown inside models[name].
	statsReq := httptest.NewRequest(http.MethodGet, "/stats", nil)
	statsReq.Header.Set("Authorization", auth)
	statsRec := httptest.NewRecorder()
	h.ServeHTTP(statsRec, statsReq)
	if statsRec.Code != 200 {
		t.Fatalf("GET /stats = %d %s", statsRec.Code, statsRec.Body.String())
	}
	var statsBody map[string]any
	_ = json.Unmarshal(statsRec.Body.Bytes(), &statsBody)
	modelsMap, _ := statsBody["models"].(map[string]any)
	flashModel, _ := modelsMap["gemini-3.7-flash"].(map[string]any)
	breakdown, _ := flashModel["account_breakdown"].([]any)
	foundAcc := false
	for _, item := range breakdown {
		if m, ok := item.(map[string]any); ok && m["account_id"] == "acc-s1" {
			foundAcc = true
			break
		}
	}
	if !foundAcc {
		t.Fatalf("expected acc-s1 in models[gemini-3.7-flash].account_breakdown, got %#v", flashModel)
	}

	// 2. /config/thinking-levels supports wire []any format and profile unlock storing explicit [].
	cfgText := `model_defaults:
  profiles:
    - name: gemini_models
      match:
        prefixes: ["gemini-"]
      lock_generation_config_indexes: [16]
      generation_config_defaults:
        thinking_config: [1, null, null, 3]
  models: {}
`
	if err := config.WriteYAML(cfgText); err != nil {
		t.Fatalf("WriteYAML: %v", err)
	}
	getTL := httptest.NewRequest(http.MethodGet, "/config/thinking-levels", nil)
	getTL.Header.Set("Authorization", auth)
	getTLRec := httptest.NewRecorder()
	h.ServeHTTP(getTLRec, getTL)
	if getTLRec.Code != 200 {
		t.Fatalf("GET /config/thinking-levels = %d %s", getTLRec.Code, getTLRec.Body.String())
	}
	var tlResp map[string]any
	_ = json.Unmarshal(getTLRec.Body.Bytes(), &tlResp)
	tlModels, _ := tlResp["models"].([]any)
	var foundArgon map[string]any
	for _, item := range tlModels {
		if m, ok := item.(map[string]any); ok && m["id"] == "gemini-4-argon" {
			foundArgon = m
			break
		}
	}
	if foundArgon == nil {
		t.Fatalf("expected gemini-4-argon in /config/thinking-levels response, got %#v", tlResp)
	}
	if foundArgon["effectiveLevel"] != "HIGH" || foundArgon["effectiveLocked"] != true {
		t.Fatalf("wire []any thinking config decode mismatch: %#v", foundArgon)
	}

	// Unlock via PUT /config/thinking-levels and verify effectiveLocked becomes false.
	putBody := `{"models":[{"model":"gemini-4-argon","locked":false}]}`
	putTL := httptest.NewRequest(http.MethodPut, "/config/thinking-levels", strings.NewReader(putBody))
	putTL.Header.Set("Content-Type", "application/json")
	putTL.Header.Set("Authorization", auth)
	putTLRec := httptest.NewRecorder()
	h.ServeHTTP(putTLRec, putTL)
	if putTLRec.Code != 200 {
		t.Fatalf("PUT /config/thinking-levels = %d %s", putTLRec.Code, putTLRec.Body.String())
	}
	var putTLResp map[string]any
	_ = json.Unmarshal(putTLRec.Body.Bytes(), &putTLResp)
	var afterArgon map[string]any
	for _, item := range putTLResp["models"].([]any) {
		if m, ok := item.(map[string]any); ok && m["id"] == "gemini-4-argon" {
			afterArgon = m
			break
		}
	}
	if afterArgon == nil || afterArgon["effectiveLocked"] != false {
		t.Fatalf("expected profile lock override to unlock model, got %#v", afterArgon)
	}

	// 3. GET /api/requests/{id}/upstream returns 200 {available:false} on preview miss, 404 on download=1.
	srv.History.Finish(history.Record{
		RequestID:  "req_noupstream01",
		StartedAt:  float64(time.Now().Unix()),
		Protocol:   "openai",
		Model:      "gemini-3.7-flash",
		StatusCode: 200,
		Result:     "success",
	})
	upPreview := httptest.NewRequest(http.MethodGet, "/api/requests/req_noupstream01/upstream", nil)
	upPreview.Header.Set("Authorization", auth)
	upPreviewRec := httptest.NewRecorder()
	h.ServeHTTP(upPreviewRec, upPreview)
	if upPreviewRec.Code != 200 {
		t.Fatalf("upstream preview miss = %d, want 200", upPreviewRec.Code)
	}
	var upPreviewBody map[string]any
	_ = json.Unmarshal(upPreviewRec.Body.Bytes(), &upPreviewBody)
	if upPreviewBody["available"] != false {
		t.Fatalf("expected available=false on preview miss, got %#v", upPreviewBody)
	}
	upDownload := httptest.NewRequest(http.MethodGet, "/api/requests/req_noupstream01/upstream?download=1", nil)
	upDownload.Header.Set("Authorization", auth)
	upDownloadRec := httptest.NewRecorder()
	h.ServeHTTP(upDownloadRec, upDownload)
	if upDownloadRec.Code != 404 {
		t.Fatalf("upstream download miss = %d, want 404", upDownloadRec.Code)
	}
}

func TestLogStreamDeliversLogsWrittenRightAfterClear(t *testing.T) {
	srv, _ := newTestServer(t, "admin-pw")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Mint an SSE stream ticket first.
	ticketReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/logs/stream-ticket", nil)
	ticketReq.Header.Set("Authorization", "Bearer admin-pw")
	ticketResp, err := http.DefaultClient.Do(ticketReq)
	if err != nil {
		t.Fatalf("stream-ticket: %v", err)
	}
	var ticketBody map[string]any
	_ = json.NewDecoder(ticketResp.Body).Decode(&ticketBody)
	ticketResp.Body.Close()
	ticket, _ := ticketBody["ticket"].(string)
	if ticket == "" {
		t.Fatalf("expected non-empty stream ticket, got %#v", ticketBody)
	}

	logging.Info("test", "before-clear-entry")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/logs/stream?level=INFO&category=all&with_cursor=1&ticket="+ticket, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open log stream: %v", err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	// The initial snapshot can include 300 entries from earlier HTTP tests
	// on one SSE data line, larger than Scanner's default 64 KiB.
	scanner.Buffer(nil, 1<<20)
	seenSnapshot := false
	seenClear := false
	seenPostClear := false
	var lastEvent string
	var buf bytes.Buffer

	for scanner.Scan() {
		line := scanner.Text()
		buf.WriteString(line + "\n")
		if strings.HasPrefix(line, "event: ") {
			lastEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			data := strings.TrimPrefix(line, "data: ")
			if lastEvent == "snapshot" && !seenSnapshot {
				seenSnapshot = true
				// Trigger clear immediately followed by a fresh log entry in the same tick window.
				logging.Clear()
				logging.Info("test", "after-clear-must-arrive")
			} else if lastEvent == "clear" {
				seenClear = true
			} else if lastEvent == "log" && strings.Contains(data, "after-clear-must-arrive") {
				seenPostClear = true
				cancel()
				break
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read log stream: %v", err)
	}
	if !seenClear {
		t.Fatalf("expected SSE clear event after Clear; stream:\n%s", buf.String())
	}
	if !seenPostClear {
		t.Fatalf("post-clear log entry was skipped by SSE stream; stream:\n%s", buf.String())
	}
}

func TestImportBodyHonorsConfiguredLimitAboveEightMiB(t *testing.T) {
	srv, _ := newTestServer(t, "fixture-admin")
	handler := srv.Handler()
	body := strings.Repeat(" ", 8<<20) + `{"cookies":"SAPISID=fixture; SID=fixture","account_id":"large"}`
	makeRequest := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/accounts/import-cookies", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture-admin")
		handler.ServeHTTP(w, r)
		return w
	}
	srv.Settings.ImportBundleMaxBytes = 8 << 20
	if w := makeRequest(); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over configured limit: %d %s", w.Code, w.Body)
	}
	srv.Settings.ImportBundleMaxBytes = 9 << 20
	if w := makeRequest(); w.Code != http.StatusOK {
		t.Fatalf("under configured limit: %d %s", w.Code, w.Body)
	}
}

func TestUsageFrameAfterFinishDoesNotProduceAnError(t *testing.T) {
	source := make(chan map[string]any, 3)
	source <- map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}}}
	source <- map[string]any{"usageMetadata": map[string]any{"totalTokenCount": 2}}
	source <- map[string]any{"error": map[string]any{"code": 502, "message": "late cleanup failure"}}
	close(source)
	count := 0
	frames, _ := forwardModelFrames(context.Background(), context.Background(), source)
	for frame := range frames {
		count++
		if frame["error"] != nil {
			t.Fatalf("successful stream acquired an error: %v", frame["error"])
		}
	}
	if count != 2 {
		t.Fatalf("got %d frames, want 2", count)
	}
}

func TestProducerDeadlinePreservesQueuedStreamOutcome(t *testing.T) {
	finish := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}}}
	usage := map[string]any{"usageMetadata": map[string]any{"totalTokenCount": 2}}
	limited := map[string]any{"error": map[string]any{"code": 429, "message": "rate limited"}}
	for _, tt := range []struct {
		name      string
		queued    []map[string]any
		wantCount int
		wantError int
		wantStart int
	}{
		{"finish and usage", []map[string]any{finish, usage}, 2, 0, 0},
		{"queued error", []map[string]any{limited}, 1, 429, 429},
		{"no terminal frame", []map[string]any{usage}, 2, 504, 0},
		{"expired before first", nil, 1, 504, 504},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer cancel()
			source := make(chan map[string]any, len(tt.queued))
			for _, frame := range tt.queued {
				source <- frame
			}
			// A producer may still be cleaning up when the deadline fires.
			defer close(source)
			count, errorCode := 0, 0
			var errorMessage string
			tracker := requestctx.NewTracker(time.Now())
			// The heartbeat may have already committed the stream. A late
			// first frame must flow even if nobody reads the startup status.
			frames, ready := forwardModelFrames(requestctx.WithTracker(ctx, tracker), t.Context(), source)
			for frame := range frames {
				count++
				if code, message, _, ok := extractFrameError(frame); ok {
					errorCode, errorMessage = code, message
				}
			}
			if first, ok := <-ready; !ok || first.code != tt.wantStart {
				t.Fatalf("unexpected first-frame status: %+v", first)
			}
			if got := tracker.Outcome(); got.ErrorCode != tt.wantError || got.Error != errorMessage {
				t.Errorf("unexpected recorded outcome: %+v", got)
			}
			if count != tt.wantCount || errorCode != tt.wantError {
				t.Fatalf("got %d frames and error %d, want %d frames and error %d", count, errorCode, tt.wantCount, tt.wantError)
			}
		})
	}
}

func TestConfigViewsUseTheirSelectedRevision(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	initial := config.Read()
	initialKeys := srv.configuredKeys(initial)
	if !validAPIKey("sk-test-key", initialKeys) {
		t.Fatal("initial key missing")
	}
	if err := config.WriteYAML(`api_keys: [new-fixture]
anti_truncation:
  enabled: true
  tool_name: updated_tool
logging:
  level: ERROR
waa:
  active_server: replacement
  servers:
    - id: replacement
      url: https://signer.invalid
`); err != nil {
		t.Fatal(err)
	}
	newConfig := config.Read()
	if next := srv.configuredKeys(newConfig); !validAPIKey("new-fixture", next) || validAPIKey("sk-test-key", next) {
		t.Fatal("credential cache did not follow the new revision")
	}
	if old := srv.configuredKeys(initial); !validAPIKey("sk-test-key", old) || validAPIKey("new-fixture", old) {
		t.Fatal("credential cache paired the old revision with new keys")
	}
	payload := srv.buildAntiTruncationPayload(initial)
	if payload["tool_name"] != "router_emit" || payload["yaml_revision"] != initial.Revision {
		t.Fatalf("anti-truncation response mixed revisions: %v", payload)
	}
	request := httptest.NewRequest(http.MethodGet, "/config", nil)
	request.Header.Set("Authorization", "Bearer admin-fixture")
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	var cfg struct {
		Revision string `json:"yaml_revision"`
		Signer   struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"active_signer_server"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &cfg); response.Code != 200 || err != nil {
		t.Fatalf("config response: status=%d error=%v", response.Code, err)
	}
	if cfg.Revision != newConfig.Revision || cfg.Signer.ID != initial.ActiveWAAServer().ID || cfg.Signer.URL != srv.Signer.ServerURL() {
		t.Fatalf("config response mixed configured and running signer: %+v", cfg)
	}
}
