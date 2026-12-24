package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

func TestCookieKeepaliveConfigAndAccountRoutes(t *testing.T) {
	srv, _ := newTestServer(t, "admin-pw")
	srv.Keepalive = accounts.NewKeepaliveManager(srv.Store, srv.Store.CommitCookieRotation, srv.globalProxyURL, func(id string) {
		srv.Rotator.ClearSessionExpired(id)
	}, srv.Rotator.RecordSessionExpired)
	h := srv.Handler()

	do := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer admin-pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// GET /config/cookie-keepalive returns defaults.
	rec := do(http.MethodGet, "/config/cookie-keepalive", "")
	if rec.Code != 200 {
		t.Fatalf("GET /config/cookie-keepalive = %d %s", rec.Code, rec.Body.String())
	}
	var cfgResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &cfgResp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cfgResp["enabled"] != true || cfgResp["interval_minutes"] != float64(15) || cfgResp["allow_direct_rotate"] != true {
		t.Fatalf("unexpected default cookie-keepalive config: %#v", cfgResp)
	}
	rev, _ := cfgResp["yaml_revision"].(string)
	if rev == "" {
		t.Fatalf("expected yaml_revision in GET /config/cookie-keepalive: %#v", cfgResp)
	}

	// Out-of-range interval rejected.
	if bad := do(http.MethodPut, "/config/cookie-keepalive", `{"interval_minutes":0}`); bad.Code != 400 {
		t.Fatalf("expected 400 for interval_minutes=0, got %d %s", bad.Code, bad.Body.String())
	}

	// Stale base_revision returns 409 Conflict.
	if conflict := do(http.MethodPut, "/config/cookie-keepalive", `{"enabled":false,"base_revision":"stale-rev"}`); conflict.Code != 409 {
		t.Fatalf("expected 409 for stale base_revision, got %d %s", conflict.Code, conflict.Body.String())
	}

	// Valid update with matching revision persists and takes effect immediately.
	rec = do(http.MethodPut, "/config/cookie-keepalive", `{"enabled":false,"interval_minutes":30,"allow_direct_rotate":false,"base_revision":"`+rev+`"}`)
	if rec.Code != 200 {
		t.Fatalf("PUT /config/cookie-keepalive = %d %s", rec.Code, rec.Body.String())
	}
	gotCfg := config.CookieKeepalive()
	if gotCfg.Enabled || gotCfg.IntervalMinutes != 30 || gotCfg.AllowDirectRotate {
		t.Fatalf("expected updated cookie keepalive config, got %+v", gotCfg)
	}

	// GET /api/accounts/keepalive exposes status snapshot and current config.
	rec = do(http.MethodGet, "/api/accounts/keepalive", "")
	if rec.Code != 200 {
		t.Fatalf("GET /api/accounts/keepalive = %d %s", rec.Code, rec.Body.String())
	}
	var snap accounts.KeepaliveSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snap.Config.IntervalMinutes != 30 || snap.Config.Enabled || snap.Config.AllowDirectRotate {
		t.Fatalf("snapshot config mismatch: %+v", snap.Config)
	}

	// POST /api/accounts/keepalive/run executes cleanly even with zero accounts.
	rec = do(http.MethodPost, "/api/accounts/keepalive/run", `{}`)
	if rec.Code != 200 {
		t.Fatalf("POST /api/accounts/keepalive/run = %d %s", rec.Code, rec.Body.String())
	}
	var batch accounts.KeepaliveBatchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &batch); err != nil {
		t.Fatalf("unmarshal batch: %v", err)
	}
	if !batch.OK {
		t.Fatalf("expected empty batch ok=true, got %+v", batch)
	}
	// Invalid account_id rejected.
	if bad := do(http.MethodPost, "/api/accounts/keepalive/run", `{"account_id":"../escape"}`); bad.Code != 400 {
		t.Fatalf("expected 400 for invalid account_id, got %d", bad.Code)
	}

	// Anchored YAML section returns 409 with cookie-keepalive guidance.
	if err := config.WriteYAML("base: &ck {enabled: true}\ncookie_keepalive: *ck\n"); err != nil {
		t.Fatalf("write anchored yaml: %v", err)
	}
	if anchored := do(http.MethodPut, "/config/cookie-keepalive", `{"enabled":false}`); anchored.Code != 409 {
		t.Fatalf("expected 409 for anchored cookie_keepalive YAML, got %d %s", anchored.Code, anchored.Body.String())
	}
}

func TestAPIKeyCreatedByIPProvenanceAndTrustProxy(t *testing.T) {
	t.Setenv("AISTUDIO_TRUST_PROXY", "0")
	srv, _ := newTestServer(t, "admin-pw")
	h := srv.Handler()

	// Without AISTUDIO_TRUST_PROXY, spoofed X-Forwarded-For must be ignored.
	req := httptest.NewRequest(http.MethodPost, "/api-keys", bytes.NewBufferString(`{"name":"Direct"}`))
	req.RemoteAddr = "198.51.100.24:54321"
	req.Header.Set("Authorization", "Bearer admin-pw")
	req.Header.Set("X-Forwarded-For", "203.0.113.99")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST /api-keys = %d %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created["created_by_ip"] != "198.51.100.24" {
		t.Fatalf("expected RemoteAddr IP 198.51.100.24, got %#v", created["created_by_ip"])
	}
	id, _ := created["id"].(string)

	// PUT rename must preserve created_by_ip.
	putReq := httptest.NewRequest(http.MethodPut, "/api-keys/"+id, bytes.NewBufferString(`{"name":"RenamedDirect"}`))
	putReq.RemoteAddr = "192.0.2.5:1111"
	putReq.Header.Set("Authorization", "Bearer admin-pw")
	putRec := httptest.NewRecorder()
	h.ServeHTTP(putRec, putReq)
	if putRec.Code != 200 {
		t.Fatalf("PUT /api-keys = %d %s", putRec.Code, putRec.Body.String())
	}
	var updated map[string]any
	if err := json.Unmarshal(putRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if updated["created_by_ip"] != "198.51.100.24" {
		t.Fatalf("expected preserved created_by_ip=198.51.100.24, got %#v", updated["created_by_ip"])
	}

	// GET /api-keys returns created_by_ip.
	getReq := httptest.NewRequest(http.MethodGet, "/api-keys", nil)
	getReq.Header.Set("Authorization", "Bearer admin-pw")
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != 200 {
		t.Fatalf("GET /api-keys = %d %s", getRec.Code, getRec.Body.String())
	}
	var list []map[string]any
	if err := json.Unmarshal(getRec.Body.Bytes(), &list); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	found := false
	for _, entry := range list {
		if entry["id"] == id {
			found = true
			if entry["created_by_ip"] != "198.51.100.24" {
				t.Fatalf("GET entry lost created_by_ip: %#v", entry)
			}
		}
	}
	if !found {
		t.Fatalf("created key %s not found in GET /api-keys: %#v", id, list)
	}
}
