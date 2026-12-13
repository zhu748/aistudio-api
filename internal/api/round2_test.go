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
	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
)

func TestStreamingPreFirstByteErrorStatus(t *testing.T) {
	srv, _ := newTestServer(t, "")

	frames := make(chan map[string]any, 1)
	frames <- map[string]any{
		"error": map[string]any{
			"code":    429,
			"message": "quota exceeded",
			"status":  "RESOURCE_EXHAUSTED",
		},
	}
	close(frames)

	rec := httptest.NewRecorder()
	var gotStatus int
	var gotMsg string
	_, ready := forwardModelFrames(t.Context(), t.Context(), frames)
	_, _, ok := srv.beginSSEStream(rec, t.Context(), ready, sseCommentHeartbeat, nil, func(status int, message, statusStr string) {
		gotStatus = status
		gotMsg = message
		srv.writeError(rec, status, message, statusStr)
	})
	if ok {
		t.Fatalf("expected beginSSEStream to return ok=false when first frame is error")
	}
	if gotStatus != 429 || rec.Code != 429 {
		t.Fatalf("expected real HTTP 429 before SSE commit, got callback=%d http=%d msg=%q", gotStatus, rec.Code, gotMsg)
	}
	if strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("must not set text/event-stream header on pre-first-byte error")
	}
}

func TestClearCooldownReturnsAccountsMapAndCleared(t *testing.T) {
	srv, _ := newTestServer(t, "pass123")
	_ = srv.Store.Create(accounts.Meta{ID: "acc_cd", Name: "CD", Tier: "Free", Enabled: true}, map[string]string{"SAPISID": "1"})
	srv.Rotator.RecordRateLimited("acc_cd", "gemini-3.8-flash")

	h := srv.Handler()
	req := httptest.NewRequest(http.MethodPost, "/rotation/clear-cooldown", strings.NewReader(`{"account_id":"acc_cd"}`))
	req.Header.Set("Authorization", "Bearer pass123")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST /rotation/clear-cooldown = %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	accountsMap, ok := body["accounts"].(map[string]any)
	if !ok || accountsMap["acc_cd"] == nil {
		t.Fatalf("expected accounts to be AllStats() object map with acc_cd, got %#v", body["accounts"])
	}
	cleared, ok := body["cleared"].([]any)
	if !ok || len(cleared) != 1 || cleared[0] != "acc_cd" {
		t.Fatalf("expected cleared=[acc_cd], got %#v", body["cleared"])
	}
}

func TestHistoryExportItemsOnlyAndSizeCap(t *testing.T) {
	srv, _ := newTestServer(t, "pass123")
	now := float64(time.Now().Unix())
	for i := 0; i < 4; i++ {
		srv.History.Finish(history.Record{
			RequestID:  "exp_" + string(rune('a'+i)),
			StartedAt:  now + float64(i),
			Model:      "gemini-3.8-flash",
			Result:     "success",
			StatusCode: 200,
			Error:      strings.Repeat("x", 120),
		})
	}

	h := srv.Handler()
	req := httptest.NewRequest(http.MethodGet, "/api/requests/export?items_only=true", nil)
	req.Header.Set("Authorization", "Bearer pass123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("export items_only = %d %s", rec.Code, rec.Body.String())
	}
	var items []any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil || len(items) != 4 {
		t.Fatalf("expected JSON array with 4 items, got len=%d (err=%v)", len(items), err)
	}

	// Enforce HistoryExportMaxBytes cap: truncates export and sets X-AIStudio-Export-Truncated header.
	firstItem, err := json.Marshal(items[0])
	if err != nil {
		t.Fatal(err)
	}
	srv.Settings.HistoryExportMaxBytes = len(firstItem) + 16
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	if rec2.Code != 200 {
		t.Fatalf("expected 200 truncated export, got %d %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("X-AIStudio-Export-Truncated") != "true" {
		t.Fatalf("expected X-AIStudio-Export-Truncated=true, got %q", rec2.Header().Get("X-AIStudio-Export-Truncated"))
	}
	var capped []any
	if err := json.Unmarshal(rec2.Body.Bytes(), &capped); err != nil || len(capped) >= 4 || len(capped) == 0 {
		t.Fatalf("expected 1..3 truncated items, got %d", len(capped))
	}
	if rec2.Body.Len() > srv.Settings.HistoryExportMaxBytes {
		t.Fatalf("export used %d bytes for a %d-byte limit", rec2.Body.Len(), srv.Settings.HistoryExportMaxBytes)
	}

	srv.Settings.HistoryExportMaxBytes = len(firstItem) - 32
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req)
	if rec3.Code != 200 || strings.TrimSpace(rec3.Body.String()) != "[]" ||
		rec3.Header().Get("X-AIStudio-Export-Truncated") != "true" ||
		rec3.Header().Get("X-AIStudio-Export-Total") != "4" {
		t.Fatalf("oversized first record: status=%d, headers=%v, body=%s", rec3.Code, rec3.Header(), rec3.Body.String())
	}
}

func TestAuthVerifyHardeningAndRateLimit(t *testing.T) {
	// Unconfigured password + no api_keys + AllowNoAuth=false -> 503.
	srv, dir := newTestServer(t, "")
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("clear config: %v", err)
	}
	config.Invalidate()
	srv.Settings.AllowNoAuth = false
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/auth/verify", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("expected 503 when auth unconfigured and AllowNoAuth=false, got %d %s", rec.Code, rec.Body.String())
	}

	// Query param ?key= must NOT authenticate /auth/verify.
	srv2, _ := newTestServer(t, "secret99")
	h2 := srv2.Handler()
	reqQ := httptest.NewRequest(http.MethodGet, "/auth/verify?key=secret99", nil)
	reqQ.RemoteAddr = "198.51.100.7:12345"
	recQ := httptest.NewRecorder()
	h2.ServeHTTP(recQ, reqQ)
	if recQ.Code != 401 {
		t.Fatalf("expected 401 when passing password in ?key= query param, got %d", recQ.Code)
	}

	// Repeated failures from same IP must eventually trigger 429 rate-limit.
	got429 := false
	for i := 0; i < 15; i++ {
		r := httptest.NewRequest(http.MethodGet, "/auth/verify", nil)
		r.RemoteAddr = "198.51.100.8:22222"
		r.Header.Set("Authorization", "Bearer wrong")
		w := httptest.NewRecorder()
		h2.ServeHTTP(w, r)
		if w.Code == 429 {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatalf("expected /auth/verify to rate-limit repeated failed attempts with 429")
	}
}

func TestClaudeCountTokensCJKAndTools(t *testing.T) {
	srv, _ := newTestServer(t, "")
	h := srv.Handler()

	body := `{
		"model": "claude-3-7-sonnet",
		"system": "你是专业助手",
		"tools": [{"name": "get_weather", "description": "Fetch weather", "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}}],
		"messages": [{"role": "user", "content": "请告诉我今天北京的天气"}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("count_tokens = %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	tokens, _ := resp["input_tokens"].(float64)
	if tokens < 25 {
		t.Fatalf("expected CJK + system + tools token count >= 25, got %v", tokens)
	}
}

func TestResumeDuplicateConflictTombstoneAndDelimiter(t *testing.T) {
	reg := newResumeRegistry()
	owner := reg.ownerMAC("tok")
	key := reg.runMAC("22222222-2222-4222-8222-222222222222")
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	run, dup := reg.create(owner, key, "req_dup_1", cancel, defaultGrace, nil)
	if dup || run == nil {
		t.Fatalf("first create failed: run=%v dup=%v", run, dup)
	}
	// Duplicate active key must report dup=true (mapped to 409 Conflict by HTTP handler).
	run2, dup2 := reg.create(owner, key, "req_dup_2", cancel, defaultGrace, nil)
	if !dup2 || run2 != nil {
		t.Fatalf("expected duplicate active run to return (nil, true), got (%v, %v)", run2, dup2)
	}

	// Mixed CRLF and LF delimiters must split at the EARLIEST boundary first!
	run.mu.Lock()
	run.isSSE = true
	run.mu.Unlock()
	mixed := []byte("data: first\n\ndata: second\r\n\r\ndata: third\n\n")
	if !run.recordWrite(reg, mixed) {
		t.Fatalf("recordWrite failed")
	}
	run.mu.Lock()
	recCount := len(run.records)
	firstRec := ""
	secondRec := ""
	if recCount >= 2 {
		firstRec = string(run.records[0].data)
		secondRec = string(run.records[1].data)
	}
	run.mu.Unlock()
	if recCount != 3 || firstRec != "data: first\n\n" || secondRec != "data: second\r\n\r\n" {
		t.Fatalf("SSE split did not honor earliest delimiter: count=%d first=%q second=%q", recCount, firstRec, secondRec)
	}

	// Tombstone pruning loop should remove expired entries cleanly on lookup.
	reg.mu.Lock()
	expiredID := combinedID(owner, reg.runMAC("expired-key"))
	reg.tombstones[expiredID] = time.Now().Add(-time.Minute)
	reg.tombOrder = append(reg.tombOrder, expiredID)
	reg.mu.Unlock()
	_, _, _ = reg.lookup(owner, reg.runMAC("other-key"))
	reg.mu.Lock()
	_, stillThere := reg.tombstones[expiredID]
	reg.mu.Unlock()
	if stillThere {
		t.Fatalf("expected expired tombstone to be pruned during lookup")
	}
}

func TestYAMLEditorCanRepairRejectedDiskRevision(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	h := srv.Handler()
	valid := config.Read()
	raw := "network: [unclosed\n"
	if err := os.WriteFile(config.ConfigFileResolution(), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	get := httptest.NewRequest(http.MethodGet, "/config", nil)
	get.Header.Set("Authorization", "Bearer admin-fixture")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, get)
	var editor struct {
		YAML     string `json:"yaml_content"`
		Revision string `json:"yaml_revision"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &editor); err != nil || w.Code != 200 || editor.YAML != raw || editor.Revision == valid.Revision {
		t.Fatalf("editor did not expose the rejected revision: %d %q %v", w.Code, w.Body, err)
	}
	if !validAPIKey("sk-test-key", srv.configuredKeys(config.Read())) || config.Read().Revision != valid.Revision {
		t.Fatal("runtime configuration did not retain the last valid document")
	}
	for _, tt := range []struct {
		revision string
		status   int
	}{{valid.Revision, 409}, {editor.Revision, 200}} {
		body, err := json.Marshal(map[string]string{"yaml_content": "api_keys: [updated-fixture]\nnetwork: {disconnect_grace_seconds: 45}\n", "base_revision": tt.revision})
		if err != nil {
			t.Fatal(err)
		}
		put := httptest.NewRequest(http.MethodPut, "/config/yaml", bytes.NewReader(body))
		put.Header = get.Header.Clone()
		res := httptest.NewRecorder()
		h.ServeHTTP(res, put)
		if res.Code != tt.status {
			t.Fatalf("editing revision %q: %d %q", tt.revision, res.Code, res.Body)
		}
	}
	if !validAPIKey("updated-fixture", srv.configuredKeys(config.Read())) || config.Read().Revision == valid.Revision {
		t.Fatal("repair did not publish the new configuration")
	}
}

func TestModelsPaginationForceRefreshAndConfigConflicts(t *testing.T) {
	srv, _ := newTestServer(t, "admin-secret")
	h := srv.Handler()

	// 1. Non-admin API key requesting force_refresh=true must get 403.
	req := httptest.NewRequest(http.MethodGet, "/v1beta/models?force_refresh=true", nil)
	req.Header.Set("x-goog-api-key", "sk-test-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("expected 403 for non-admin force_refresh, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Pagination with pageSize=2 returns nextPageToken and next page slices cleanly.
	reqP1 := httptest.NewRequest(http.MethodGet, "/v1beta/models?pageSize=2&pageToken=0", nil)
	reqP1.Header.Set("x-goog-api-key", "sk-test-key")
	recP1 := httptest.NewRecorder()
	h.ServeHTTP(recP1, reqP1)
	if recP1.Code != 200 {
		t.Fatalf("page 1 = %d %s", recP1.Code, recP1.Body.String())
	}
	var p1 map[string]any
	_ = json.Unmarshal(recP1.Body.Bytes(), &p1)
	models1, _ := p1["models"].([]any)
	nextTok, _ := p1["nextPageToken"].(string)
	if len(models1) != 2 || nextTok != "2" {
		t.Fatalf("expected 2 models and nextPageToken=2, got len=%d next=%q", len(models1), nextTok)
	}

	// 3. Duplicate API key creation must return 409.
	dupKeyReq := httptest.NewRequest(http.MethodPost, "/api-keys", bytes.NewBufferString(`{"name":"Dup","key":"sk-test-key"}`))
	dupKeyReq.Header.Set("Authorization", "Bearer admin-secret")
	dupKeyReq.Header.Set("Content-Type", "application/json")
	dupKeyRec := httptest.NewRecorder()
	h.ServeHTTP(dupKeyRec, dupKeyReq)
	if dupKeyRec.Code != 409 {
		t.Fatalf("expected 409 on duplicate API key, got %d %s", dupKeyRec.Code, dupKeyRec.Body.String())
	}

	// 4. PUT /config/yaml with stale base_revision must return 409 Conflict.
	yamlReq := httptest.NewRequest(http.MethodPut, "/config/yaml", bytes.NewBufferString(`{"yaml_content":"logging:\n  level: DEBUG\n","base_revision":"stale-rev"}`))
	yamlReq.Header.Set("Authorization", "Bearer admin-secret")
	yamlReq.Header.Set("Content-Type", "application/json")
	yamlRec := httptest.NewRecorder()
	h.ServeHTTP(yamlRec, yamlReq)
	if yamlRec.Code != 409 {
		t.Fatalf("expected 409 on stale config YAML revision, got %d %s", yamlRec.Code, yamlRec.Body.String())
	}
}
