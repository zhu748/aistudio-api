package rotator

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

func TestLateSuccessKeepsNewerAccountCooldownAndAuthState(t *testing.T) {
	store, err := accounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(accounts.Meta{ID: "fixture", Enabled: true}, nil); err != nil {
		t.Fatal(err)
	}
	r := New(store, "", false)
	const model = "gemini-3.8-flash"
	started := time.Now().Add(-time.Second)
	r.RecordRateLimited("fixture", model)
	r.RecordAuthError("fixture", model)
	r.RecordAttemptOutcome("fixture", model, started, true, map[string]any{"total_tokens": 9})
	report := r.AllStats()["fixture"]
	if r.IsAccountAvailable("fixture", model) || report["auth_errors"] != 1 || report["today_total_tokens"] != 9 || report["today_total_success"] != 1 {
		t.Fatalf("delayed output erased new account health or lost quota usage: %+v", report)
	}
	r.RecordAttemptOutcome("fixture", model, time.Now(), true, nil)
	if !r.IsAccountAvailable("fixture", model) || r.AllStats()["fixture"]["auth_errors"] != 0 {
		t.Fatal("a genuinely newer successful attempt did not clear the cooldown")
	}
}

func TestClearCooldownClearsSessionExpiredWhenDailyModelsEmpty(t *testing.T) {
	dir := t.TempDir()
	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	meta := accounts.Meta{
		ID:       "acc-exp",
		Name:     "acc-exp",
		Group:    "test",
		Tier:     "Free",
		AuthUser: "0",
		Enabled:  true,
	}
	if err := store.Create(meta, map[string]string{"SID": "s"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	rot := New(store, filepath.Join(dir, "rotator.json"), true)
	rot.RecordSessionExpired(meta.ID, true)

	// Confirm SessionExpired is set while DailyModels is empty.
	before := rot.AllStats()[meta.ID]
	if expired, _ := before["session_expired"].(bool); !expired {
		t.Fatalf("expected session_expired=true before ClearCooldown, got %#v", before)
	}

	cleared := rot.ClearCooldown(meta.ID, "")
	if len(cleared) == 0 {
		t.Fatalf("expected ClearCooldown to report cleared account %q", meta.ID)
	}
	after := rot.AllStats()[meta.ID]
	if expired, _ := after["session_expired"].(bool); expired {
		t.Fatalf("expected session_expired=false after ClearCooldown, got %#v", after)
	}
}

func TestResolveTierQuotaPrefersSpecializedRuleOverGeneric(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	yamlContent := `tier_quotas:
  Pro:
    flash_models:
      match:
        contains: ["flash"]
      daily_limit: 150
    image_models:
      match:
        contains: ["image"]
      daily_limit: 50
    default_limit: 40
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	// Model matches both "flash" (generic) and "image" (specialized): image_models (50) must win.
	if got := ResolveTierQuota("Pro", "gemini-2.5-flash-image-preview"); got != 50 {
		t.Fatalf("ResolveTierQuota(Pro, gemini-2.5-flash-image-preview) = %d, want 50", got)
	}
}

func TestRoundRobinRespectsExclusionsAndWraps(t *testing.T) {
	store, err := accounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c", "a", "b"} {
		if err := store.Create(accounts.Meta{ID: id, Enabled: true}, nil); err != nil {
			t.Fatal(err)
		}
	}
	r := New(store, "", false)
	r.cfg.Strategy = "round_robin"
	for _, tc := range []struct{ current, skip, want string }{{"a", "", "b"}, {"a", "b", "c"}, {"c", "", "a"}, {"b", "b", "c"}} {
		got := r.NextAvailable("model", tc.current, nil, map[string]bool{tc.skip: true})
		if got == nil || got.ID != tc.want {
			t.Errorf("case %+v: selected %+v", tc, got)
		}
	}
}

func TestDailyTokenTotalsWithPartialUsage(t *testing.T) {
	account := accounts.Meta{ID: "fixture", Enabled: true}
	path := filepath.Join(t.TempDir(), "rotator.json")
	r := New(nil, path, true)
	// A stream may end after only the input or output counters arrived.
	r.RecordOutcome(account.ID, "input", true, map[string]any{"prompt_tokens": 17, "cached_tokens": 4})
	r.RecordOutcome(account.ID, "output", true, map[string]any{
		"completion_tokens": 5, "completion_tokens_details": map[string]any{"reasoning_tokens": 2},
	})
	r.RecordOutcome(account.ID, "reported", true, map[string]any{
		"prompt_tokens": 8, "completion_tokens": 3, "total_tokens": 15,
	})
	r.RecordUsage(account.ID, "partial", 3, 4, 1, 2, 0)

	if err := r.SaveState(); err != nil {
		t.Fatal(err)
	}
	report := New(nil, path, true).ReportAccounts([]accounts.Meta{account})
	daily := report.Accounts[account.ID]["today_models"].(map[string]ModelReport)
	for model, want := range map[string]int{"input": 17, "output": 5, "reported": 15, "partial": 7} {
		if got := daily[model].TotalTokens; got != want {
			t.Errorf("%s: total tokens = %d, want %d", model, got, want)
		}
	}
	if got := report.Accounts[account.ID]["today_total_tokens"]; got != 44 {
		t.Errorf("account: total tokens = %v, want 44", got)
	}
}
