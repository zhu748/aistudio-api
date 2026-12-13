package api

import (
	"testing"

	"aistudioapi/internal/config"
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
