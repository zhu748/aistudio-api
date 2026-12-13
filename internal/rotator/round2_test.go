package rotator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

func TestRotatorAllStatsFrontendContract(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
rotator:
  strategy: least_used
tier_quotas:
  free:
    a_flash:
      match: "gemini-3.8-flash"
      daily_limit: 20
    z_wildcard:
      match: "gemini-3.8-*"
      daily_limit: 50
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	_ = store.Create(accounts.Meta{ID: "free_a", Name: "Free A", Tier: "Free", Enabled: true}, map[string]string{"SAPISID": "1"})
	rot := New(store, filepath.Join(dir, "rotator.json"), false)

	// RecordOutcome single-flush updates requests + tokens; RecordRateLimited puts only one model into cooldown -> partial availability.
	rot.RecordOutcome("free_a", "gemini-3.8-flash", true, map[string]any{
		"prompt_tokens":     100,
		"completion_tokens": 50,
		"total_tokens":      150,
	})
	rot.RecordRateLimited("free_a", "gemini-3.8-flash")
	rot.RecordOutcome("free_a", "gemini-3.8-pro", true, nil)

	if rot.Strategy() != "least_used" {
		t.Fatalf("Strategy() = %q, want least_used", rot.Strategy())
	}

	all := rot.AllStats()
	st, ok := all["free_a"]
	if !ok {
		t.Fatalf("missing free_a stats: %#v", all)
	}
	if st["availability"] != "partial" {
		t.Fatalf("expected availability=partial when model cooldown active, got %v", st["availability"])
	}
	if avail, _ := st["is_available"].(bool); !avail {
		t.Fatalf("expected is_available=true for partial model cooldown, got %v", st["is_available"])
	}
	if cd, ok := st["model_cooldowns"].(map[string]int); !ok || cd == nil {
		t.Fatalf("model_cooldowns must be a non-nil map[string]int, got %T (%#v)", st["model_cooldowns"], st["model_cooldowns"])
	}
	mr, ok := st["model_requests"].(map[string]int)
	if !ok || mr["gemini-3.8-flash"] != 1 {
		t.Fatalf("expected model_requests[gemini-3.8-flash]=1, got %#v", st["model_requests"])
	}
	mrl, ok := st["model_rate_limited"].(map[string]int)
	if !ok || mrl["gemini-3.8-flash"] != 1 {
		t.Fatalf("expected model_rate_limited[gemini-3.8-flash]=1, got %#v", st["model_rate_limited"])
	}
	if _, ok := st["model_drip_mode"].(map[string]bool); !ok {
		t.Fatalf("expected model_drip_mode map[string]bool, got %T", st["model_drip_mode"])
	}

	// Check the actual wire representation, not the Go container type.
	data, err := json.Marshal(st["today_models"])
	if err != nil {
		t.Fatal(err)
	}
	var todayModels map[string]any
	if err := json.Unmarshal(data, &todayModels); err != nil {
		t.Fatal(err)
	}
	flashEntry, ok := todayModels["gemini-3.8-flash"].(map[string]any)
	if !ok {
		t.Fatalf("missing today_models[gemini-3.8-flash]: %#v", todayModels)
	}
	// ResolveTierQuota must match the more specific rule (20) deterministically over wildcard (50).
	if flashEntry["configured_quota"] != float64(20) {
		t.Fatalf("expected configured_quota=20 (deterministic exact match), got %v", flashEntry["configured_quota"])
	}
	if flashEntry["rate_limited"] != float64(1) {
		t.Fatalf("expected today_models rate_limited=1, got %v", flashEntry["rate_limited"])
	}
	if _, ok := flashEntry["quota_used_percent"].(float64); !ok {
		t.Fatalf("expected quota_used_percent float64, got %T", flashEntry["quota_used_percent"])
	}
	if _, ok := flashEntry["drip_mode"].(bool); !ok {
		t.Fatalf("expected drip_mode bool, got %T", flashEntry["drip_mode"])
	}
	if avail, ok := flashEntry["is_available"].(bool); !ok || avail {
		t.Fatalf("expected model is_available=false during cooldown, got %#v", flashEntry["is_available"])
	}
}

func TestRotatorVerificationRequiredExcluded(t *testing.T) {
	dir := t.TempDir()
	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	_ = store.Create(accounts.Meta{
		ID:                   "ver_1",
		Name:                 "Needs Verification",
		Tier:                 "Free",
		Enabled:              true,
		VerificationRequired: true,
	}, map[string]string{"SAPISID": "1"})
	rot := New(store, filepath.Join(dir, "rotator.json"), false)

	if rot.IsAccountAvailable("ver_1", "gemini-3.8-flash") {
		t.Fatalf("VerificationRequired account must not be available")
	}
	if next := rot.GetNextAccount("gemini-3.8-flash", "", "", nil, nil, false); next != nil {
		t.Fatalf("VerificationRequired account must be excluded even from fallback, got %+v", next)
	}
}
