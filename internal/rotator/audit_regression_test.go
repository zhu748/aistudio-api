package rotator

import (
	"os"
	"path/filepath"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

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
