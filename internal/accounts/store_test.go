package accounts

import (
	"testing"
)

func TestIsValidAccountID(t *testing.T) {
	valid := []string{"acct_1", "env_abc123_u0", "a-b.c_0"}
	for _, id := range valid {
		if !IsValidAccountID(id) {
			t.Fatalf("expected valid id %q", id)
		}
	}
	invalid := []string{"", ".", "..", "../etc", "a/b", `a\b`, "a..b", "bad id", "a\x00b"}
	for _, id := range invalid {
		if IsValidAccountID(id) {
			t.Fatalf("expected invalid id %q to be rejected", id)
		}
	}
}

func TestSplitCookieEntriesAndProxyExtraction(t *testing.T) {
	raw := "SAPISID=aaa; __Secure-1PSID=bbb+http://127.0.0.1:7890\nSAPISID=ccc; __Secure-1PSID=ddd+turn:user:pass@relay.example.com:3478?transport=tcp"
	entries := SplitCookieEntries(raw)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d: %#v", len(entries), entries)
	}
	if p := ExtractProxyFromText(entries[0]); p != "http://127.0.0.1:7890" {
		t.Fatalf("entry 0 proxy = %q", p)
	}
	if p := ExtractProxyFromText(entries[1]); p != "turn:user:pass@relay.example.com:3478?transport=tcp" {
		t.Fatalf("entry 1 proxy = %q", p)
	}
	c0, err := ParseRawCookies(entries[0])
	if err != nil || c0["SAPISID"] != "aaa" || c0["__Secure-1PSID"] != "bbb" {
		t.Fatalf("entry 0 cookies = %#v, err=%v", c0, err)
	}
	c1, err := ParseRawCookies(entries[1])
	if err != nil || c1["SAPISID"] != "ccc" || c1["__Secure-1PSID"] != "ddd" {
		t.Fatalf("entry 1 cookies = %#v, err=%v", c1, err)
	}
}

func TestStorePresetsAndApply(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Create(Meta{ID: "acct_free", Name: "Free", Tier: "Free", Group: "g1", Enabled: true}, map[string]string{"SAPISID": "1"}); err != nil {
		t.Fatalf("create free: %v", err)
	}
	if err := store.Create(Meta{ID: "acct_pro", Name: "Pro", Tier: "Pro", Group: "g2", Enabled: true}, map[string]string{"SAPISID": "2"}); err != nil {
		t.Fatalf("create pro: %v", err)
	}
	if err := store.SetActive("acct_free"); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	saved, err := store.CreateOrUpdatePreset(Preset{
		Name:        "Only Pro",
		Action:      "filter_tier",
		TargetTiers: []string{"Pro"},
	})
	if err != nil {
		t.Fatalf("CreateOrUpdatePreset: %v", err)
	}
	if saved.ID == "" {
		t.Fatalf("expected generated preset ID")
	}
	enabled, disabled, err := store.ApplyPreset(saved.ID)
	if err != nil {
		t.Fatalf("ApplyPreset: %v", err)
	}
	if len(enabled) != 1 || enabled[0] != "acct_pro" || len(disabled) != 1 || disabled[0] != "acct_free" {
		t.Fatalf("unexpected preset apply result: enabled=%v disabled=%v", enabled, disabled)
	}
	if store.ActiveID() != "" {
		t.Fatalf("expected disabled activeID to be cleared, got %q", store.ActiveID())
	}
	// Reload from disk to confirm meta.json was updated.
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	mFree, _ := reloaded.Get("acct_free")
	mPro, _ := reloaded.Get("acct_pro")
	if mFree.Enabled || !mPro.Enabled {
		t.Fatalf("persisted enabled flags mismatch: free=%v pro=%v", mFree.Enabled, mPro.Enabled)
	}

	// Reject path-traversal IDs on Create.
	if err := store.Create(Meta{ID: "../escape"}, map[string]string{"SAPISID": "x"}); err == nil {
		t.Fatalf("expected traversal ID to fail")
	}
}
