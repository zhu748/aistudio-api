package accounts

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestWave2EffectiveCookieGroupIDTempCleanupAndPresetsGuard(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleTmp := filepath.Join(dir, ".acc1.json.tmp-99999")
	if err := os.WriteFile(staleTmp, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "presets.json"), []byte(`{"p1":{"name":"Preset 1"},"p2":null}`), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp file %s removed on NewStore, got err=%v", staleTmp, err)
	}

	presets := store.Presets()
	if len(presets) < 1 || presets[0].ID != "p1" {
		t.Fatalf("expected p1 preset loaded cleanly, got %#v", presets)
	}

	ck := "ck_123"
	if got := EffectiveCookieGroupID(Meta{ID: "acc_explicit", CookieID: &ck, CreatedAt: "2026-01-02T03:04:05Z"}); got != "ck_123" {
		t.Fatalf("explicit CookieID = %q, want ck_123", got)
	}
	if got := EffectiveCookieGroupID(Meta{ID: "acc_created", CreatedAt: "2026-01-02T03:04:05Z"}); got != "cookie_2026-01-02T03:04" {
		t.Fatalf("created_at fallback = %q", got)
	}
	if got := EffectiveCookieGroupID(Meta{ID: "acc_id_only"}); got != "cookie_acc_id_only" {
		t.Fatalf("id fallback = %q, want cookie_acc_id_only", got)
	}
}

func TestWave3ExtractAndPersistSetCookies(t *testing.T) {
	hdr := http.Header{}
	hdr.Add("Set-Cookie", "SIDCC=new_sidcc; Path=/; HttpOnly")
	hdr.Add("Set-Cookie", "__Secure-1PSIDTS=deleted; Path=/")
	hdr.Add("Set-Cookie", "__Secure-3PSIDTS=old_gstatic; Domain=fonts.gstatic.com; Path=/")
	hdr.Add("Set-Cookie", "__Secure-1PSIDCC=expired_zero; Max-Age=0; Path=/")
	hdr.Add("Set-Cookie", "IGNORED_NON_WHITELIST=abc; Path=/")

	got := ExtractSetCookies(hdr)
	if len(got) != 1 || got["SIDCC"] != "new_sidcc" {
		t.Fatalf("ExtractSetCookies = %#v, want only SIDCC=new_sidcc", got)
	}

	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	staleSnapshot := map[string]string{"SID": "sid1", "SIDCC": "old_sidcc", "__Secure-1PSIDTS": "old_ts"}
	if err := store.Create(Meta{ID: "a1", Name: "A1", Tier: "Free", Enabled: true}, map[string]string{
		"SID":              "sid1",
		"SIDCC":            "old_sidcc",
		"__Secure-1PSIDTS": "newer_ts_on_disk",
	}); err != nil {
		t.Fatal(err)
	}
	changed, err := store.PersistSetCookies(store.AuthPath("a1"), staleSnapshot, got)
	if err != nil {
		t.Fatalf("PersistSetCookies: %v", err)
	}
	if len(changed) != 1 || changed[0] != "SIDCC" {
		t.Fatalf("changed = %#v, want [SIDCC]", changed)
	}
	saved, err := store.LoadCookies("a1")
	if err != nil {
		t.Fatal(err)
	}
	if saved["SIDCC"] != "new_sidcc" || saved["__Secure-1PSIDTS"] != "newer_ts_on_disk" {
		t.Fatalf("PersistSetCookies reverted newer disk cookie or missed SIDCC: %#v", saved)
	}
}
