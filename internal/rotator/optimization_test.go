package rotator

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"aistudioapi/internal/accounts"
)

func TestWave2ScalarOverridesSiblingsRemoveAndCleanupGhosts(t *testing.T) {
	// 1. Scalar tier_quotas.overrides must resolve directly across tiers.
	raw := map[string]any{
		"overrides": map[string]any{
			"gemini-2.5-pro": 77,
			"gemini-2.5-flash": map[string]any{
				"Pro":           88,
				"default_limit": 12,
			},
		},
	}
	if got := resolveTierQuota(raw, "Free", "models/gemini-2.5-pro"); got != 77 {
		t.Fatalf("scalar override = %d, want 77", got)
	}
	if got := resolveTierQuota(raw, "pro", "gemini-2.5-flash"); got != 88 {
		t.Fatalf("map tier override = %d, want 88", got)
	}
	if got := resolveTierQuota(raw, "Free", "gemini-2.5-flash"); got != 12 {
		t.Fatalf("map default_limit = %d, want 12", got)
	}

	// 2. Sibling quota cooldown propagation + RateLimitedRequest + RemoveAccount + CleanupGhosts slice encoding.
	dir := t.TempDir()
	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Create(accounts.Meta{
		ID:      "acc1",
		Name:    "A1",
		Tier:    "Free",
		Enabled: true,
	}, map[string]string{"SID": "sid"}); err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rot := New(store, filepath.Join(dir, "state.json"), false)
	rot.SetQuotaSiblingsProvider(func(modelID string) []string {
		switch modelID {
		case "gemini-2.5-pro", "models/gemini-2.5-pro", "gemini-2.5-pro-preview":
			return []string{"gemini-2.5-pro", "gemini-2.5-pro-preview"}
		default:
			return []string{modelID}
		}
	})

	rot.RecordRateLimited("acc1", "gemini-2.5-pro")
	rot.RecordRateLimitedRequest("acc1", "gemini-2.5-pro")
	if rot.IsAccountAvailable("acc1", "gemini-2.5-pro-preview") {
		t.Fatal("expected quota-family sibling model to be unavailable during cooldown")
	}
	if !rot.IsAccountAvailable("acc1", "gemini-2.5-flash") {
		t.Fatal("unrelated model should remain available")
	}

	stats := rot.AllStats()
	st := stats["acc1"]
	if st == nil {
		t.Fatal("missing acc1 stats")
	}
	if reqs, _ := st["requests"].(int); reqs != 1 {
		t.Fatalf("requests = %#v, want 1", st["requests"])
	}
	if errs, _ := st["errors"].(int); errs != 0 {
		t.Fatalf("429 must not inflate errors, got %#v", st["errors"])
	}

	removedCount, removedIDs := rot.CleanupGhosts()
	if removedCount != 0 || removedIDs == nil {
		t.Fatalf("expected non-nil empty removedIDs slice, got count=%d slice=%#v", removedCount, removedIDs)
	}
	encoded, err := json.Marshal(removedIDs)
	if err != nil || string(encoded) != "[]" {
		t.Fatalf("CleanupGhosts JSON = %s (%v), want []", string(encoded), err)
	}

	if !rot.RemoveAccount("acc1") {
		t.Fatal("expected RemoveAccount to return true for tracked account")
	}
	if rot.RemoveAccount("acc1") {
		t.Fatal("expected second RemoveAccount call to return false")
	}
	if _, exists := rot.stats["acc1"]; exists {
		t.Fatal("expected acc1 stats entry deleted from rotator map")
	}
	if reqs, _ := rot.AllStats()["acc1"]["requests"].(int); reqs != 0 {
		t.Fatalf("expected acc1 stats reset to 0 after RemoveAccount, got %d", reqs)
	}
}
