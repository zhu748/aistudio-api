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

func TestAccountGroupProjectedListIsolatedDuringReassignment(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"b", "a"} {
		if err := s.Create(Meta{ID: id, Group: "A", CookieID: new("original")}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// An edit between rows must not block on projection, or mix a pre-move
	// group with a post-move revision. The callback owns its mutable fields.
	before, _ := s.Get("b")
	rows := ProjectList(s, func(m Meta) Meta {
		if m.ID == "a" {
			if _, err := s.SetGroup("b", "B", nil, before.GroupRevision()); err != nil {
				t.Fatal(err)
			}
		}
		*m.CookieID = "detached"
		return m
	})
	if len(rows) != 2 || rows[0].ID != "a" || rows[1].ID != "b" || rows[1].Group != "A" || rows[1].GroupRevision() != before.GroupRevision() {
		t.Fatalf("mixed account snapshot: %+v", rows)
	}
	current := s.List()
	if *current[0].CookieID != "original" || *current[1].CookieID != "original" || current[1].Group != "B" || current[1].GroupRevision() == before.GroupRevision() {
		t.Fatalf("unexpected store state after projection: %+v", current)
	}
}

func TestAccountGroupRevisionOnlyTracksTargetAndGroup(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Create(Meta{ID: "a", Group: "A", CookieID: new("linked")}, nil); err != nil {
		t.Fatal(err)
	}
	start, _ := s.Get("a")
	if _, err := s.ToggleGroup("A", true); err != nil {
		t.Fatal(err)
	}
	other, err := s.Edit("a", func(m *Meta) {
		m.Name, m.Notes, m.Tier = "renamed", "notes", "Pro"
		m.Email, m.ProxyURL = new("user@example.invalid"), new("http://proxy.invalid:8080")
		m.VerificationRequired = true
	})
	if err != nil || other.GroupRevision() != start.GroupRevision() || other.DeleteRevision() == start.DeleteRevision() {
		t.Fatalf("wrong revision after unrelated edits: %+v, %v", other, err)
	}
	moved, err := s.SetGroup("a", "B", nil, start.GroupRevision())
	if err != nil || moved.Notes != "notes" || !moved.Enabled || !moved.VerificationRequired || moved.GroupRevision() == start.GroupRevision() {
		t.Fatalf("move lost other fields: %+v, %v", moved, err)
	}
	// A replacement Meta may carry an old token. Restoring old field values
	// must not restore a previous confirmation.
	if err := s.Update(start); err != nil {
		t.Fatal(err)
	}
	row, _ := s.Get("a")
	if row.GroupRevision() == moved.GroupRevision() || row.GroupRevision() == start.GroupRevision() {
		t.Fatal("Update reused a stale revision")
	}
	for _, mutate := range []func(*Meta){
		func(m *Meta) { m.AuthUser = "2" },
		func(m *Meta) { m.CookieID = new("relinked") },
		func(m *Meta) { m.CreatedAt = "2000-01-01 00:00:00" },
	} {
		next, err := s.Edit("a", mutate)
		if err != nil || next.GroupRevision() == row.GroupRevision() || next.DeleteRevision() == row.DeleteRevision() {
			t.Fatalf("identity change did not revoke confirmations: %+v, %v", next, err)
		}
		row = next
	}
}

func TestAccountProfileRevisionsFollowInstanceAndOnlyChangedFields(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Create(Meta{ID: "a", Name: "original", Group: "A", CookieID: new("linked")}, nil); err != nil {
		t.Fatal(err)
	}
	start, _ := s.Get("a")
	instance := start.EditInstance()
	if !ValidProfileRevision(instance) || start.FieldEdits() != nil {
		t.Fatal("new account lacks an instance or already has overrides")
	}
	row, err := s.Edit("a", func(m *Meta) {
		m.Name, m.Group, m.Enabled = "new", "B", true
		m.LastUsed = new("now")
	})
	first := row.EditRevision("name")
	if err != nil || !ValidProfileRevision(first) || first == instance || row.EditInstance() != instance ||
		row.EditRevision("notes") != instance || row.EditRevision("proxy_url") != instance {
		t.Fatalf("rename invalidated a sibling field or lost identity: %v", err)
	}
	// A detached projection, previous copy or caller-supplied Meta cannot
	// mutate or revive the original field conditions.
	row.FieldEdits().Name = "other"
	if row.EditRevision("name") != first || start.EditRevision("name") != instance {
		t.Fatal("shared mutable revisions")
	}
	if err := s.Update(start); err != nil {
		t.Fatal(err)
	}
	row, _ = s.Get("a")
	second := row.EditRevision("name")
	if second == first || second == instance || row.EditInstance() != instance {
		t.Fatal("restoring a field restored a revision or changed instance")
	}
	if _, err := s.ToggleGroup("A", true); err != nil {
		t.Fatal(err)
	}
	row, err = s.Edit("a", func(m *Meta) {
		m.Notes, m.ProxyURL, m.Tier = "sibling", new("http://fixture.invalid:8080"), "Pro"
		m.Email, m.VerificationRequired = new("fixture@example.invalid"), true
	})
	if err != nil || row.EditInstance() != instance || row.EditRevision("name") != second ||
		row.EditRevision("notes") == instance || row.EditRevision("proxy_url") == instance {
		t.Fatalf("other fields lost the rename revision: %v", err)
	}
	for _, mutate := range []func(*Meta){
		func(m *Meta) { m.CreatedAt = "2000-01-01 00:00:00" },
		func(m *Meta) { m.AuthUser = "2" },
		func(m *Meta) { m.CookieID = new("other") },
	} {
		next, err := s.Edit("a", mutate)
		if err != nil || next.EditInstance() == row.EditInstance() || next.FieldEdits() != nil {
			t.Fatalf("reassignment did not reset all conditions: %v", err)
		}
		row = next
	}
}
