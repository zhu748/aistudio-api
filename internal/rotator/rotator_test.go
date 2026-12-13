package rotator

import (
	"path/filepath"
	"testing"

	"aistudioapi/internal/accounts"
)

func TestRotatorFallbackRespectsTierAndSessionExpired(t *testing.T) {
	dir := t.TempDir()
	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	_ = store.Create(accounts.Meta{ID: "free_1", Name: "Free", Tier: "Free", Group: "default", Enabled: true}, map[string]string{"SAPISID": "1"})
	_ = store.Create(accounts.Meta{ID: "pro_1", Name: "Pro", Tier: "Pro", Group: "vip", Enabled: true}, map[string]string{"SAPISID": "2"})

	rot := New(store, filepath.Join(dir, "rotator.json"), false)

	// Mark pro_1 rate limited so normal candidate list is empty for Pro-required model.
	rot.RecordRateLimited("pro_1", "gemini-4-argon")

	// Fallback must still select pro_1 (cooling down) and NEVER free_1!
	next := rot.GetNextAccount("gemini-4-argon", "", "", []string{"Pro", "Ultra"}, nil, false)
	if next == nil || next.ID != "pro_1" {
		t.Fatalf("expected pro_1 fallback, got %+v", next)
	}

	// Now mark pro_1 session expired: fallback must return nil (never expired or wrong tier).
	rot.RecordSessionExpired("pro_1", true)
	if next := rot.GetNextAccount("gemini-4-argon", "", "", []string{"Pro", "Ultra"}, nil, false); next != nil {
		t.Fatalf("expected nil when only matching tier account is expired, got %+v", next)
	}

	// Verify TotalRateLimited incremented and ClearCooldown deduplicates IDs.
	all := rot.AllStats()
	if rl, _ := all["pro_1"]["rate_limited"].(int); rl != 1 {
		t.Fatalf("expected rate_limited=1, got %v", all["pro_1"]["rate_limited"])
	}
	rot.RecordRateLimited("free_1", "model-a")
	rot.RecordRateLimited("free_1", "model-b")
	touched := rot.ClearCooldown("free_1", "")
	if len(touched) != 1 || touched[0] != "free_1" {
		t.Fatalf("expected deduplicated touched [free_1], got %v", touched)
	}
}

func TestRotatorStaleDayResetsInAllStats(t *testing.T) {
	dir := t.TempDir()
	store, _ := accounts.NewStore(filepath.Join(dir, "accounts"))
	_ = store.Create(accounts.Meta{ID: "a1", Name: "A1", Tier: "Free", Enabled: true}, map[string]string{"SAPISID": "1"})
	rot := New(store, filepath.Join(dir, "rotator.json"), false)
	rot.RecordRequest("a1", "gemini-3.7-flash", true)

	// Force stale date.
	rot.mu.Lock()
	rot.stats["a1"].DailyDateLA = "2020-01-01"
	rot.mu.Unlock()

	all := rot.AllStats()
	dm := all["a1"]["today_models"].(map[string]ModelReport)
	if len(dm) != 0 {
		t.Fatalf("expected stale today_models to reset, got %v", dm)
	}
}
