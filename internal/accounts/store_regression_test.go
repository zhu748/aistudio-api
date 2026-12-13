package accounts

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAccountProbeKeepsCurrentEditsAndRejectsStaleCredentials(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(Meta{ID: "parent", Name: "account", Enabled: true}, map[string]string{"SAPISID": "first"}); err != nil {
		t.Fatal(err)
	}
	before, cookies, err := store.LoadCredentials("parent")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Edit("parent", func(m *Meta) {
		m.Notes = "current note"
		m.Group = "current group"
		m.Tier = "Ultra"
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitAccountProbe(before, cookies, "", "Pro", nil); !errors.Is(err, ErrAccountProbeStale) {
		t.Fatalf("stale tier overwrote a newer setting: %v", err)
	}
	email := "account@example.test"
	updated, err := store.CommitAccountProbe(before, cookies, email, "", nil)
	if err != nil || updated.DisplayName() != email || updated.Tier != "Ultra" || updated.Notes != "current note" {
		t.Fatalf("probe lost a concurrent edit: %+v %v", updated, err)
	}
	if err := store.createProbedSubAccount(before, cookies, Meta{ID: "sub", AuthUser: "1"}); err != nil {
		t.Fatal(err)
	}
	if child, ok := store.Get("sub"); !ok || child.Group != "current group" {
		t.Fatalf("sub-account reused an old account group: %+v", child)
	}
	if err := store.UpdateAccountCookies("parent", map[string]string{"SAPISID": "replacement"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitAccountProbe(updated, cookies, "old@example.test", "", nil); !errors.Is(err, ErrCookiesChanged) {
		t.Fatalf("old credential probe was accepted: %v", err)
	}
	if err := store.createProbedSubAccount(before, cookies, Meta{ID: "stale_sub", AuthUser: "2"}); !errors.Is(err, ErrCookiesChanged) {
		t.Fatalf("old credential probe added a sub-account: %v", err)
	}
}

func TestCookieRotationRetainsEditsAndRejectsStaleReply(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"account", "sibling", "other"} {
		anchor := "shared"
		if id == "other" {
			anchor = "unrelated"
		}
		if err := store.Create(Meta{ID: id, Enabled: true}, map[string]string{"SAPISID": anchor, "__Secure-1PSIDTS": "old"}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := store.LoadCookies("account")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Edit("account", func(meta *Meta) { meta.Notes = "new notes" }); err != nil {
		t.Fatal(err)
	}
	changed, err := store.CommitCookieRotation("account", before, map[string]string{"__Secure-1PSIDTS": "fresh"})
	if err != nil || len(changed) != 1 {
		t.Fatalf("cookie rotation = %v, %v", changed, err)
	}
	if _, err := store.CommitCookieRotation("account", before, map[string]string{"__Secure-1PSIDTS": "stale"}); !errors.Is(err, ErrCookiesChanged) {
		t.Fatalf("stale cookie rotation: %v", err)
	}
	for id, want := range map[string]string{"account": "fresh", "sibling": "fresh", "other": "old"} {
		cookies, err := store.LoadCookies(id)
		if err != nil || cookies["__Secure-1PSIDTS"] != want {
			t.Fatalf("%s cookie rotation: %v, %v", id, cookies, err)
		}
	}
	meta, _ := store.Get("account")
	if meta.Notes != "new notes" || meta.LastRotatedAt == nil {
		t.Fatalf("rotation lost an unrelated edit: %+v", meta)
	}
}

func TestDeleteRestoresAccountIfRegistryCannotCommit(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(Meta{ID: "account", Enabled: true}, map[string]string{"SAPISID": "fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetActive("account"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(store.registryPath(), filepath.Join(store.Dir(), "saved-registry.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(store.registryPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete("account"); err == nil {
		t.Fatal("expected registry persistence to fail")
	}
	cookies, err := store.LoadCookies("account")
	if err != nil || cookies["SAPISID"] != "fixture" || store.ActiveID() != "account" {
		t.Fatalf("failed delete lost account state: %v, %v", cookies, err)
	}
}

func TestCookieGroupDeleteRejectsStalePreviewAndRollsBackFailedSave(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	group := "group"
	for _, id := range []string{"a", "b"} {
		meta := Meta{ID: id, Name: id, CookieID: &group, Enabled: true}
		if err := store.Create(meta, map[string]string{"SAPISID": id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetActive("a"); err != nil {
		t.Fatal(err)
	}
	_, stale := store.CookieGroup(group)
	if _, err := store.Edit("a", func(m *Meta) { m.Name = "new name" }); err != nil {
		t.Fatal(err)
	}
	if n, err := store.DeleteCookieGroup(group, stale); n != 0 || !errors.Is(err, ErrCookieGroupChanged) {
		t.Fatalf("stale preview deleted %d accounts, err=%v", n, err)
	}

	_, revision := store.CookieGroup(group)
	registry := store.registryPath()
	if err := os.Rename(registry, registry+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry, 0o700); err != nil {
		t.Fatal(err)
	}
	if n, err := store.DeleteCookieGroup(group, revision); n != 0 || err == nil {
		t.Fatalf("failed registry save reported %d deletions, err=%v", n, err)
	}
	if members, _ := store.CookieGroup(group); len(members) != 2 || store.ActiveID() != "a" {
		t.Fatalf("failed registry save changed membership: %+v", members)
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(registry+".backup", registry); err != nil {
		t.Fatal(err)
	}
	if n, err := store.DeleteCookieGroup(group, revision); n != 2 || err != nil || store.ActiveID() != "" {
		t.Fatalf("retry deleted %d accounts, active=%q, err=%v", n, store.ActiveID(), err)
	}
}

func TestCookieRotationRollsBackCredentialFilesOnRegistryFailure(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	before := map[string]string{"SAPISID": "shared", "__Secure-1PSIDTS": "old"}
	for _, id := range []string{"source", "sibling"} {
		if err := store.Create(Meta{ID: id, Enabled: true}, before); err != nil {
			t.Fatal(err)
		}
	}
	registry := store.registryPath()
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitCookieRotation("source", before, map[string]string{"__Secure-1PSIDTS": "new"}); err == nil {
		t.Fatal("expected the registry write to fail")
	}
	for _, id := range []string{"source", "sibling"} {
		cookies, err := store.LoadCookies(id)
		meta, _ := store.Get(id)
		if err != nil || cookies["__Secure-1PSIDTS"] != "old" || meta.LastRotatedAt != nil {
			t.Fatalf("%s changed on failed rotation, err=%v", id, err)
		}
	}
}

func TestEnvOwnershipSurvivesRestartAndBadConfig(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"env_manual", "env_0123456789"} {
		if err := store.Create(Meta{ID: id, CookieID: &id}, map[string]string{"SID": "local"}); err != nil {
			t.Fatal(err)
		}
	}
	report, err := injectEntries(store, []envEntry{{Cookies: "SAPISID=fixture"}})
	if err != nil || len(report.CreatedIDs) != 1 {
		t.Fatalf("initial sync: %v %v", report, err)
	}
	store, err = NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := injectEntries(store, []envEntry{{Cookies: "invalid"}}); err == nil || len(store.List()) != 3 {
		t.Fatal("invalid config should retain accounts")
	}
	report, err = injectEntries(store, nil)
	if err != nil || len(report.PrunedIDs) != 1 {
		t.Fatalf("prune: %v %v", report, err)
	}
	for _, id := range []string{"env_manual", "env_0123456789"} {
		if _, ok := store.Get(id); !ok {
			t.Errorf("manual account %s removed", id)
		}
	}
}

func TestBatchEnableRollbackOnMetadataFailure(t *testing.T) {
	for _, action := range []string{"group", "preset"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			store, err := NewStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"a", "b"} {
				if err := store.Create(Meta{ID: id, Group: "team", Enabled: true}, map[string]string{"SAPISID": "test"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.SetActive("a"); err != nil {
				t.Fatal(err)
			}
			if err := store.SavePreset(Preset{ID: "off", Name: "off", Action: "disable_all"}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "b", "meta.json")
			if err := os.Rename(path, path+".bak"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if action == "group" {
				_, err = store.ToggleGroup("team", false)
			} else {
				_, _, err = store.ApplyPreset("off")
			}
			if err == nil {
				t.Fatal("metadata failure was ignored")
			}
			if store.ActiveID() != "a" {
				t.Fatal("active account changed")
			}
			for _, m := range store.List() {
				if !m.Enabled {
					t.Errorf("%s disabled after failed update", m.ID)
				}
			}
			data, err := os.ReadFile(filepath.Join(dir, "a", "meta.json"))
			var meta Meta
			if err != nil || json.Unmarshal(data, &meta) != nil || !meta.Enabled {
				t.Fatalf("metadata not restored: %v %s", err, data)
			}
		})
	}
}

func TestEnvUpdateRestoresMetadataOnCredentialFailure(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	entry := envEntry{Cookies: "SAPISID=fixture"}
	report, err := injectEntries(store, []envEntry{entry})
	if err != nil {
		t.Fatal(err)
	}
	id := report.CreatedIDs[0]
	path := store.AuthPath(id)
	if err := os.Rename(path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	entry.Proxy = "http://localhost:12345"
	if _, err := injectEntries(store, []envEntry{entry}); err == nil {
		t.Fatal("credential write failure ignored")
	}
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, current := range []*Store{store, reloaded} {
		if m, ok := current.Get(id); !ok || m.ProxyURL != nil {
			t.Fatalf("failed import changed proxy: %+v", m.ProxyURL)
		}
	}
}
