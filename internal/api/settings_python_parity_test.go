package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aistudioapi/internal/config"
)

func settingsCall(t *testing.T, h http.Handler, method, path, body, token string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var obj map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &obj); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return w.Code, obj
}

func TestSettingsParityRestrictedConfigProjection(t *testing.T) {
	s, _ := newTestServer(t, "")
	raw := `api_keys: [sk-test-key]
waa:
  servers:
    - id: fixture
      headers: {X-Example: test-header-value, X-Other: second-fixture}
      auth_token_env: EXAMPLE_ADMIN_SETTING
`
	if err := config.WriteYAML(raw); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	code, obj := settingsCall(t, h, "GET", "/config", "", "sk-test-key")
	if code != 200 {
		t.Fatal(code)
	}
	visible := obj["yaml_content"].(string)
	for _, secret := range []string{"test-header-value", "second-fixture", "EXAMPLE_ADMIN_SETTING"} {
		if strings.Contains(visible, secret) {
			t.Error("restricted YAML did not redact configured credential metadata")
		}
	}
	if !strings.Contains(visible, "X-Example") || !strings.Contains(visible, "***") {
		t.Fatal("expected placeholder while preserving field layout")
	}
	for _, item := range []struct{ path, key string }{{"/config", "yaml_revision"}, {"/config/keepalive", "yaml_revision"}, {"/config/reconnect", "base_revision"}, {"/config/anti-truncation", "yaml_revision"}} {
		code, obj = settingsCall(t, h, "GET", item.path, "", "sk-test-key")
		rev, _ := obj[item.key].(string)
		if code != 200 || len(rev) != 64 || rev == config.Revision() {
			t.Errorf("%s exposed a raw config fingerprint or invalid receipt", item.path)
		}
	}
	if config.Read().Raw != raw || config.Read().ActiveWAAServer().Headers["X-Example"] != "test-header-value" {
		t.Fatal("projection changed live config")
	}
}

func TestSettingsParityRestrictedConfigAliases(t *testing.T) {
	s, _ := newTestServer(t, "")
	if err := config.WriteYAML("api_keys: [sk-test-key]\nshared: &h {X-Example: private-header}\nwaa: {servers: [{headers: *h}]}\n"); err != nil {
		t.Fatal(err)
	}
	code, obj := settingsCall(t, s.Handler(), "GET", "/config", "", "sk-test-key")
	if code != 200 || strings.Contains(obj["yaml_content"].(string), "private-header") {
		t.Fatal("restricted YAML exposed an aliased private header")
	}
}

func TestSettingsParityPanelValidationAndLegacyModelKey(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	const raw = `model_defaults:
  models:
    models/Gemini-4-Argon:
      generation_config_defaults:
        max_tokens: 11
        thinking_config: [1, 200, null, 2]
    local-plain: {generation_config_defaults: {max_tokens: 9}}
`
	if err := config.WriteYAML(raw); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	token := "admin-fixture"
	code, obj := settingsCall(t, h, "GET", "/config/thinking-levels", "", token)
	if code != 200 {
		t.Fatal(code)
	}
	find := func(obj map[string]any, id string) map[string]any {
		for _, v := range obj["models"].([]any) {
			m := v.(map[string]any)
			if m["id"] == id {
				return m
			}
		}
		return nil
	}
	if got := find(obj, "gemini-4-argon"); got == nil || got["level"] != "MEDIUM" || got["source"] != "model" {
		t.Errorf("legacy ID not reported as explicit model override: %+v", got)
	}
	if len(obj["unlisted"].([]any)) != 0 {
		t.Error("unrelated config appeared as an unlisted thinking override")
	}
	for _, detail := range []string{`{"model":"gemini-4-argon","level":77}`, `{"model":"gemini-4-argon","level":2.8}`, `{"model":"gemini-4-argon","level":false}`, `{"model":"gemini-3.8-flash-tts","level":"LOW"}`} {
		code, _ = settingsCall(t, h, "PUT", "/config/thinking-levels", `{"models":[`+detail+`]}`, token)
		if code != 400 || config.Read().Raw != raw {
			t.Errorf("bad setting persisted: %s (%d)", detail, code)
		}
	}
	code, obj = settingsCall(t, h, "PUT", "/config/thinking-levels", `{"models":[{"model":"gemini-4-argon","level":"HIGH"}]}`, token)
	if code != 200 || find(obj, "gemini-4-argon")["level"] != "HIGH" {
		t.Fatal("valid update missing")
	}
	models := config.Read().Document["model_defaults"].(map[string]any)["models"].(map[string]any)
	cfg := models["models/Gemini-4-Argon"].(map[string]any)["generation_config_defaults"].(map[string]any)
	values, _ := cfg["thinking_config"].([]any)
	if len(models) != 2 || len(values) != 4 || values[1] != 200 || values[3] != 3 || cfg["max_tokens"] != 11 {
		t.Fatalf("legacy config damaged or duplicated: %#v", models)
	}
	code, _ = settingsCall(t, h, "PUT", "/config/thinking-levels", `{"models":[{"model":"gemini-4-argon","level":null}]}`, token)
	models = config.Read().Document["model_defaults"].(map[string]any)["models"].(map[string]any)
	cfg = models["models/Gemini-4-Argon"].(map[string]any)["generation_config_defaults"].(map[string]any)
	if code != 200 || cfg["thinking_config"] != nil || cfg["max_tokens"] != 11 {
		t.Fatal("null did not remove only the explicit thinking override")
	}
}

func TestSettingsParityRawGraceAndPanelDefaults(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	before := config.Read()
	for _, raw := range []string{"network: {disconnect_grace_seconds: 121}", "network: {disconnect_grace_seconds: -1}", "network: {disconnect_grace_seconds: null}", "network: {disconnect_grace_seconds: true}", "network: {disconnect_grace_seconds: 0.3}"} {
		body, _ := json.Marshal(map[string]string{"yaml_content": raw})
		code, _ := settingsCall(t, h, "PUT", "/config/yaml", string(body), "admin-fixture")
		if code != 400 || config.Read().Revision != before.Revision {
			t.Errorf("invalid raw grace was saved: %s, %d", raw, code)
		}
	}
	code, obj := settingsCall(t, h, "PUT", "/config/keepalive", `{"url":""}`, "admin-fixture")
	if code != 200 || obj["interval"] != float64(60) {
		t.Errorf("omitted interval: %d %#v", code, obj)
	}
	for _, body := range []string{`{"interval":0}`, `{"interval":null}`} {
		code, _ = settingsCall(t, h, "PUT", "/config/keepalive", body, "admin-fixture")
		if code != 400 {
			t.Errorf("accepted invalid interval %s", body)
		}
	}
	code, obj = settingsCall(t, h, "GET", "/config/anti-truncation", "", "admin-fixture")
	if code != 200 {
		t.Fatal(code)
	}
	for _, v := range obj["available_models"].([]any) {
		m := v.(map[string]any)
		if m["id"] == "gemini-3.8-flash-tts" {
			t.Error("audio-only model listed as a text variant option")
		}
	}
}

func TestSettingsParityReconnectOwnsOnlyItsField(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h, token := s.Handler(), "admin-fixture"
	const initial = "network: {disconnect_grace_seconds: 18, keepalive_interval: 30}\n"
	if err := config.WriteYAML(initial); err != nil {
		t.Fatal(err)
	}
	code, got := settingsCall(t, h, "GET", "/config/reconnect", "", token)
	rev, _ := got["base_revision"].(string)
	if code != 200 || len(rev) != 64 {
		t.Fatal("missing field receipt")
	}
	for _, body := range []string{`{"disconnect_grace_seconds":7}`, `{"disconnect_grace_seconds":7,"base_revision":""}`, `{"disconnect_grace_seconds":7,"base_revision":"` + rev + `","misspelled":true}`} {
		c, _ := settingsCall(t, h, "PUT", "/config/reconnect", body, token)
		if c != 400 || config.Read().Raw != initial {
			t.Errorf("unversioned/invalid write accepted: %d", c)
		}
	}
	if err := config.WriteYAML(strings.Replace(initial, "30", "45", 1)); err != nil {
		t.Fatal(err)
	}
	body := `{"disconnect_grace_seconds":10,"base_revision":"` + rev + `"}`
	code, next := settingsCall(t, h, "PUT", "/config/reconnect", body, token)
	if code != 200 || next["disconnect_grace_seconds"] != float64(10) || config.NetworkSettings()["keepalive_interval"] != 45 {
		t.Fatalf("unrelated edit blocked or lost: %d %#v", code, next)
	}
	code, _ = settingsCall(t, h, "PUT", "/config/reconnect", body, token)
	if code != 409 {
		t.Fatalf("stale field edit status %d", code)
	}
	if err := config.WriteYAML("template: &net {disconnect_grace_seconds: 20}\nnetwork: *net\n"); err != nil {
		t.Fatal(err)
	}
	code, got = settingsCall(t, h, "GET", "/config/reconnect", "", token)
	if code != 200 || got["base_revision"] != nil {
		t.Fatalf("unsafe field was offered for editing: %d %#v", code, got)
	}
}

func TestSettingsParityLegacyAPIKeySelectors(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	const raw = `api_keys: ["  sample-one  ", {key: "  sample-two ", color: blue}, {key: 12345}]`
	if err := config.WriteYAML(raw); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	for _, key := range []string{"sample-one", "sample-two", "12345"} {
		id := hashKey(key)
		code, obj := settingsCall(t, h, "PUT", "/api-keys/"+id, `{"name":"new label"}`, "admin-fixture")
		if code != 200 || obj["id"] != id || obj["key"] != key {
			t.Errorf("could not edit key by advertised ID: %d", code)
		}
		code, _ = settingsCall(t, h, "POST", "/api-keys", `{"name":"retry","key":"`+key+`"}`, "admin-fixture")
		if code != 409 {
			t.Errorf("normalized duplicate %q not rejected", key)
		}
		code, _ = settingsCall(t, h, "DELETE", "/api-keys/"+id, "", "admin-fixture")
		if code != 200 {
			t.Errorf("could not remove key by advertised ID: %d", code)
		}
	}
	if len(config.APIKeyItems()) != 0 {
		t.Fatal("a removed legacy key remained active")
	}
}

func TestSettingsParityKeepaliveReportsValidatedJob(t *testing.T) {
	s, _ := newTestServer(t, "")
	if err := config.WriteYAML("api_keys: [sk-test-key]\nnetwork:\n  keepalive_url: 'https://fixture.invalid/health?token=fixture-only-value'\n"); err != nil {
		t.Fatal(err)
	}
	s.Settings.KeepaliveURL = "not-a-url"
	h := s.Handler()
	code, obj := settingsCall(t, h, "GET", "/config/keepalive", "", "sk-test-key")
	if code != 200 || obj["running"] != false || strings.Contains(obj["yaml_url"].(string), "fixture-only-value") {
		t.Fatal("status or restricted saved URL did not match effective policy")
	}
	s.Settings.KeepaliveURL = "https://fixture.invalid/health?token=fixture-only-value"
	code, obj = settingsCall(t, h, "GET", "/config/keepalive", "", "sk-test-key")
	if code != 200 || obj["running"] != true || strings.Contains(obj["url"].(string), "fixture-only-value") {
		t.Fatal("valid URL was not projected safely")
	}
	_, obj = settingsCall(t, h, "GET", "/config", "", "sk-test-key")
	if strings.Contains(obj["yaml_content"].(string), "fixture-only-value") {
		t.Fatal("restricted raw view exposed keepalive query credential")
	}
}
