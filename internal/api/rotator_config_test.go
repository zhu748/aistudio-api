package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aistudioapi/internal/config"
)

func TestRotatorConfigEndpointsDriftSaveConflictAndSync(t *testing.T) {
	s, _ := newTestServer(t, "admin-pass")
	legacyYAML := `api_keys: [sk-keep-1]
compat:
  openai:
    default_model: gemini-3.7-flash
enhancements:
  hide_native_thinking:
    enabled: true
rotator:
  strategy: sticky
  stickiness_bonus: 400
  stickiness_threshold: 0.8
tier_quotas:
  Free:
    default_limit: 20
  overrides:
    gemini-helium: 100
`
	if err := config.WriteYAML(legacyYAML); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()

	// GET /config exposes rotator_drift_count > 0.
	code, cfgObj := settingsCall(t, h, http.MethodGet, "/config", "", "admin-pass")
	if code != 200 {
		t.Fatalf("GET /config status=%d obj=%+v", code, cfgObj)
	}
	if count, ok := cfgObj["rotator_drift_count"].(float64); !ok || count < 1 {
		t.Fatalf("expected rotator_drift_count > 0, got %#v", cfgObj["rotator_drift_count"])
	}

	// GET /config/rotator returns drift, defaults, and reset_info.
	code, rotObj := settingsCall(t, h, http.MethodGet, "/config/rotator", "", "admin-pass")
	if code != 200 {
		t.Fatalf("GET /config/rotator status=%d obj=%+v", code, rotObj)
	}
	rev, _ := rotObj["yaml_revision"].(string)
	if len(rev) != 64 {
		t.Fatalf("expected 64-char revision, got %q", rev)
	}
	drift, _ := rotObj["drift"].([]any)
	if len(drift) == 0 {
		t.Fatal("expected non-empty drift list")
	}
	resetInfo, _ := rotObj["reset_info"].(map[string]any)
	if resetInfo["timezone"] != "America/Los_Angeles" {
		t.Fatalf("unexpected reset_info: %+v", resetInfo)
	}

	// Validation error returns 400.
	code, _ = settingsCall(t, h, http.MethodPut, "/config/rotator", `{"base_revision":"`+rev+`","rotator":{"strategy":"invalid"}}`, "admin-pass")
	if code != 400 {
		t.Fatalf("expected 400 on invalid strategy, got %d", code)
	}

	// Sync defaults preserves api_keys, compat, enhancements, and overrides.
	syncBody, _ := json.Marshal(map[string]any{
		"base_revision":      rev,
		"sync_rotator":       true,
		"sync_quotas":        true,
		"preserve_overrides": true,
	})
	code, syncObj := settingsCall(t, h, http.MethodPost, "/config/rotator/sync-defaults", string(syncBody), "admin-pass")
	if code != 200 {
		t.Fatalf("POST /config/rotator/sync-defaults status=%d obj=%+v", code, syncObj)
	}
	if afterDrift, _ := syncObj["drift"].([]any); len(afterDrift) != 0 {
		t.Fatalf("expected zero drift after sync, got %+v", afterDrift)
	}
	newRev, _ := syncObj["yaml_revision"].(string)

	// Stale base_revision returns 409 conflict.
	staleBody := `{"base_revision":"` + rev + `","rotator":{"strategy":"sticky","stickiness_bonus":2000}}`
	code, _ = settingsCall(t, h, http.MethodPut, "/config/rotator", staleBody, "admin-pass")
	if code != 409 {
		t.Fatalf("expected 409 on stale revision, got %d", code)
	}

	// PUT /config/rotator saves large token numbers without scientific notation.
	putBody, _ := json.Marshal(map[string]any{
		"base_revision": newRev,
		"tier_quotas": map[string]any{
			"Pro": map[string]any{
				"default_limit": 50,
				"flash_models": map[string]any{
					"match":             map[string]any{"contains": []string{"flash"}},
					"daily_limit":       100,
					"daily_token_limit": 25000000,
				},
			},
			"overrides": map[string]any{
				"gemini-helium": 120,
			},
		},
	})
	r := httptest.NewRequest(http.MethodPut, "/config/rotator", strings.NewReader(string(putBody)))
	r.Header.Set("Authorization", "Bearer admin-pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("PUT /config/rotator status=%d body=%s", w.Code, w.Body.String())
	}
	rawSaved := config.Read().Raw
	if strings.Contains(rawSaved, "e+07") || !strings.Contains(rawSaved, "25000000") {
		t.Fatalf("expected clean integer 25000000 in saved YAML, got:\n%s", rawSaved)
	}
	if !strings.Contains(rawSaved, "sk-keep-1") || !strings.Contains(rawSaved, "hide_native_thinking") || !strings.Contains(rawSaved, "gemini-helium: 120") {
		t.Fatalf("expected user fields & overrides preserved in saved YAML, got:\n%s", rawSaved)
	}
}
