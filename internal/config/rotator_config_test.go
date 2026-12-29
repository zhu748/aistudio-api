package config

import (
	"slices"
	"strings"
	"testing"
)

func TestDetectRotatorDriftAndSyncPreservesUserFields(t *testing.T) {
	defaults, err := DefaultDocument()
	if err != nil {
		t.Fatal(err)
	}
	if drift := DetectRotatorDrift(defaults); len(drift) != 0 {
		t.Fatalf("embedded defaults must have zero drift, got %+v", drift)
	}

	legacy, err := ParseYAML([]byte(`
api_keys:
  - sk-keep-me
compat:
  openai:
    default_model: gemini-3.7-flash
meow_wrap:
  enabled: true
  custom_persona: keep-persona
enhancements:
  hide_native_thinking:
    enabled: true
logging:
  level: DEBUG
rotator:
  strategy: sticky
  stickiness_bonus: 400
  stickiness_threshold: 0.8
tier_quotas:
  Free:
    flash_models:
      match:
        contains: ["flash"]
      daily_limit: 50
    default_limit: 20
  overrides:
    gemini-helium: 100
paid_model_rules:
  pro_required:
    contains: ["argon"]
model_defaults:
  profiles:
    - name: image_models
      match:
        contains: ["image"]
`))
	if err != nil {
		t.Fatal(err)
	}
	drift := DetectRotatorDrift(legacy)
	if len(drift) == 0 {
		t.Fatal("expected drift on legacy config")
	}
	paths := make([]string, 0, len(drift))
	for _, item := range drift {
		paths = append(paths, item.Path)
	}
	for _, want := range []string{
		"rotator.stickiness_bonus",
		"rotator.tier_weights.Pro_Trial",
		"tier_quotas.Free",
		"tier_quotas.Free.daily_token_limit",
		"paid_model_rules.pro_required.contains",
		"model_defaults.profiles.image_models.match.contains",
	} {
		if !slices.Contains(paths, want) {
			t.Errorf("expected drift path %q in %v", want, paths)
		}
	}

	if err := SyncRotatorDefaults(legacy, true, true, true); err != nil {
		t.Fatal(err)
	}
	if after := DetectRotatorDrift(legacy); len(after) != 0 {
		t.Fatalf("expected zero drift after sync, got %+v", after)
	}

	// Verify user-owned sections & overrides remain intact.
	keys, _ := legacy["api_keys"].([]any)
	if len(keys) != 1 || keys[0] != "sk-keep-me" {
		t.Fatalf("api_keys lost: %#v", legacy["api_keys"])
	}
	mw, _ := legacy["meow_wrap"].(map[string]any)
	if mw["custom_persona"] != "keep-persona" {
		t.Fatalf("meow_wrap lost: %#v", mw)
	}
	enh, _ := legacy["enhancements"].(map[string]any)
	if hnt, _ := enh["hide_native_thinking"].(map[string]any); hnt["enabled"] != true {
		t.Fatalf("enhancements lost: %#v", enh)
	}
	lg, _ := legacy["logging"].(map[string]any)
	if lg["level"] != "DEBUG" {
		t.Fatalf("logging lost: %#v", lg)
	}
	tq, _ := legacy["tier_quotas"].(map[string]any)
	ov, _ := tq["overrides"].(map[string]any)
	if ov["gemini-helium"] != 100 {
		t.Fatalf("overrides lost: %#v", ov)
	}
}

func TestValidateRotatorAndQuotasAndNormalizeNumbers(t *testing.T) {
	if err := ValidateRotatorAndQuotas(map[string]any{"strategy": "bad"}, nil); err == nil || !strings.Contains(err.Error(), "strategy") {
		t.Fatalf("expected strategy validation error, got %v", err)
	}
	if err := ValidateRotatorAndQuotas(map[string]any{"stickiness_threshold": 1.5}, nil); err == nil {
		t.Fatal("expected threshold validation error")
	}
	if err := ValidateRotatorAndQuotas(map[string]any{"max_retries": 0}, nil); err == nil {
		t.Fatal("expected max_retries validation error")
	}
	if err := ValidateRotatorAndQuotas(nil, map[string]any{
		"Free": map[string]any{
			"default_limit": 20,
			"bad_rule": map[string]any{
				"match":       map[string]any{"contains": []any{}},
				"daily_limit": 10,
			},
		},
	}); err == nil {
		t.Fatal("expected empty match validation error")
	}
	if err := ValidateRotatorAndQuotas(nil, map[string]any{
		"Free": map[string]any{
			"default_limit": 20,
			"tok_rule": map[string]any{
				"match":             map[string]any{"contains": []any{"flash"}},
				"daily_limit":       50,
				"daily_token_limit": -1,
			},
		},
	}); err == nil {
		t.Fatal("expected negative daily_token_limit error")
	}

	norm := NormalizeWholeNumbers(map[string]any{
		"tokens": float64(25000000),
		"weight": float64(0.75),
	}).(map[string]any)
	if v, ok := norm["tokens"].(int64); !ok || v != 25000000 {
		t.Fatalf("expected int64(25000000), got %T %#v", norm["tokens"], norm["tokens"])
	}
	if v, ok := norm["weight"].(float64); !ok || v != 0.75 {
		t.Fatalf("expected float64(0.75), got %T %#v", norm["weight"], norm["weight"])
	}
}

func TestDefaultHistoryRetentionLimits(t *testing.T) {
	t.Setenv("AISTUDIO_HISTORY_DAYS", "")
	t.Setenv("AISTUDIO_HISTORY_MAX_ROWS", "")
	s := Load()
	if s.HistoryDays != 3 {
		t.Fatalf("default HistoryDays = %d, want 3", s.HistoryDays)
	}
	if s.HistoryMaxRows != 100 {
		t.Fatalf("default HistoryMaxRows = %d, want 100", s.HistoryMaxRows)
	}
}
