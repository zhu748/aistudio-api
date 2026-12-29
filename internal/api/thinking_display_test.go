package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"aistudioapi/internal/config"
	"aistudioapi/internal/modeldefs"
)

func TestThinkingPanelSeparatesStoredAndEffectiveSettings(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	const profile = `model_defaults:
  profiles:
    - match: {exact: [gemini-4-argon]}
      lock_generation_config_indexes: [16]
      clear_generation_config_indexes: [16]
      generation_config_defaults: {thinking_config: {level: MEDIUM}}
`
	load := func(raw string) {
		t.Helper()
		if err := config.WriteYAML(raw); err != nil {
			t.Fatal(err)
		}
	}
	check := func(method, body string, level, lock, effective any, active bool, source string) {
		t.Helper()
		code, obj := settingsCall(t, h, method, "/config/thinking-levels", body, "admin-fixture")
		if code != 200 {
			t.Fatal(code)
		}
		for _, v := range obj["models"].([]any) {
			row := v.(map[string]any)
			if row["id"] != "gemini-4-argon" {
				continue
			}
			for name, want := range map[string]any{
				"level": level, "locked": lock, "effectiveLevel": effective, "effectiveLocked": active, "source": source,
			} {
				if got, ok := row[name]; !ok || got != want {
					t.Errorf("%s %s = %v (present %t), want %v", method, name, got, ok, want)
				}
			}
			return
		}
		t.Fatal("model missing")
	}
	load(profile)
	check("GET", "", nil, nil, nil, false, "default")
	check("PUT", `{"models":[{"model":"gemini-4-argon","level":"HIGH","locked":true}]}`, "HIGH", true, nil, false, "default")
	check("GET", "", "HIGH", true, nil, false, "default")
	// An explicit empty clear list restores the inherited level and lock.
	load(profile + `  models:
    gemini-4-argon: {clear_generation_config_indexes: []}
`)
	check("GET", "", nil, nil, "MEDIUM", true, "profile")
	const lockOnly = `model_defaults:
  models:
    gemini-4-argon:
      lock_generation_config_indexes: [16]
`
	load(lockOnly)
	check("GET", "", nil, true, nil, false, "default")
	load(lockOnly + "      generation_config_defaults: {thinking_config: {budget: 200}}\n")
	check("GET", "", nil, true, nil, true, "default")
	check("PUT", `{"models":[{"model":"gemini-4-argon","locked":false}]}`, nil, false, nil, false, "default")
	check("GET", "", nil, false, nil, false, "default")
}

// Compare the whole GET response to the original fixed keys, including empty
// arrays and nulls. The first spelling of each catalog ID supplies its metadata.
func TestThinkingPanelCatalogProjection(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	if err := config.WriteYAML(`model_defaults:
  models:
    模型: {lock_generation_config_indexes: []}
    models/Local-Unlisted: {generation_config_defaults: {thinking_config: {level: HIGH}}}
    unrelated: {generation_config_defaults: {max_tokens: 9}}
`); err != nil {
		t.Fatal(err)
	}
	check := func(want []map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/config/thinking-levels", nil)
		r.Header.Set("Authorization", "Bearer admin-fixture")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		var expected bytes.Buffer
		enc := json.NewEncoder(&expected)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(map[string]any{"models": want, "unlisted": []string{"local-unlisted", "模型"}}); err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), expected.Bytes()) {
			t.Fatalf("catalog status %d: got %s, want %s", w.Code, w.Body, expected.String())
		}
	}
	seen := map[string]bool{}
	want := []map[string]any{}
	for _, m := range s.Discovery.Models() {
		id, _ := m["id"].(string)
		key := modeldefs.NormalizeModelName(id)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		display, _ := m["displayName"].(string)
		image, _ := m["is_image_model"].(bool)
		audio, _ := m["is_audio_model"].(bool)
		video, _ := m["is_video_model"].(bool)
		// The fixture catalog contains integer lists or no declaration.
		levels := []int{}
		if raw := m["thinkingLevels"]; raw != nil {
			data, err := json.Marshal(raw)
			if err != nil || json.Unmarshal(data, &levels) != nil {
				t.Fatalf("invalid fixture levels for %s: %v", id, raw)
			}
			slices.Sort(levels)
		}
		want = append(want, map[string]any{
			"id": id, "displayName": display,
			"supportedLevels": levels, "defaultLevel": m["defaultThinkingLevel"],
			"level": nil, "locked": nil, "effectiveLevel": nil, "effectiveLocked": false, "source": "default",
			"isImageModel": image, "isAudioModel": audio, "isVideoModel": video,
		})
	}
	check(want)
	s.Discovery = nil
	check([]map[string]any{})
}

func TestThinkingPanelMixedBatch(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	const raw = `model_defaults:
  models:
    models/Local:
      lock_generation_config_indexes: [3, 16, 9, 16]
      generation_config_defaults: {thinking_config: [1, 64]}
`
	if err := config.WriteYAML(raw); err != nil {
		t.Fatal(err)
	}
	put := func(last string) int {
		body := `{"models":[{"model":"local","locked":false},{"model":"other","level":null},` + last + `]}`
		code, _ := settingsCall(t, h, "PUT", "/config/thinking-levels", body, "admin-fixture")
		return code
	}
	for _, bad := range []string{
		`{"model":"gemini-3.8-flash-tts","level":"LOW"}`,
		`{"model":"local","level":0}`,
		`{"model":"local","level":1.5}`,
	} {
		if code := put(bad); code != 400 || config.Read().Raw != raw {
			t.Fatalf("late invalid level: %d, %s", code, config.Read().Raw)
		}
	}
	if code := put(`{"model":"local","level":"xhigh","locked":null}`); code != 200 {
		t.Fatal(code)
	}
	models := config.Get()["model_defaults"].(map[string]any)["models"].(map[string]any)
	got, err := json.Marshal(models)
	if err != nil || string(got) != `{"models/Local":{"generation_config_defaults":{"thinking_config":[1,64,null,6]},"lock_generation_config_indexes":[3,9]}}` {
		t.Fatalf("saved models: %s (%v)", got, err)
	}
}

func TestThinkingPanelDeclaredLists(t *testing.T) {
	raw := []int{3, 1}
	levels := (&Server{}).supportedThinkingLevels([]map[string]any{
		{"id": "missing"},
		{"id": "blank", "thinkingLevels": []any(nil)},
		{"id": "typed", "thinkingLevels": []any{6}},
		{"id": "typed", "thinkingLevels": raw},
		{"id": "models/TYPED", "thinkingLevels": "invalid"},
		{"id": "mixed", "thinkingLevels": []any{3.9, 1, int64(2), "4", nil, false, 0, 1}},
	})
	if len(levels) != 3 || levels["blank"] == nil || len(levels["blank"]) != 0 ||
		!slices.Equal(levels["typed"], []int{1, 3}) || !slices.Equal(raw, []int{3, 1}) ||
		!slices.Equal(levels["mixed"], []int{0, 1, 1, 2, 3}) {
		t.Fatalf("declared levels = %v, input = %v", levels, raw)
	}
}

func TestThinkingPanelFiltersLiveOffMarkerBeforeSorting(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	raw := []int{6, 4, 1, 2, 3}
	models := []map[string]any{
		{"id": "live-model", "thinkingLevels": raw},
		{"id": "extra-high-model", "thinkingLevels": []int{3, 6}},
	}
	levels := s.supportedThinkingLevels(models)
	if !slices.Equal(levels["live-model"], []int{1, 2, 3, 4}) ||
		!slices.Equal(levels["extra-high-model"], []int{3, 6}) || raw[0] != 6 {
		t.Fatalf("selectable levels=%v, catalog mutated=%v", levels, raw[0] != 6)
	}
}
