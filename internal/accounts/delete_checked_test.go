package accounts

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestAccountDeleteRevisionTracksProfilesNotActivity(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	group := "together"
	for _, id := range []string{"a", "b"} {
		if err := s.Create(Meta{ID: id, CookieID: &group, Enabled: true, Name: "same"}, map[string]string{"SID": "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := s.Get("a")
	b, _ := s.Get("b")
	_, preview := s.CookieGroup(group)
	if a.DeleteRevision() == b.DeleteRevision() || !hex128Pattern.MatchString(a.DeleteRevision()) {
		t.Fatal("need distinct revisions")
	}
	if err := s.SetActive("a"); err != nil {
		t.Fatal(err)
	}
	now, used := float64(42), "12:00"
	activity, err := s.Edit("a", func(m *Meta) { m.TierCheckedAt = &now; m.LastUsed = &used })
	if err != nil || activity.DeleteRevision() != a.DeleteRevision() {
		t.Fatalf("activity caused a conflict: %v", err)
	}
	if _, err := s.CommitCookieRotation("a", map[string]string{"SID": "fixture"}, map[string]string{"__Secure-1PSIDTS": "updated"}); err != nil {
		t.Fatal(err)
	}
	if _, rev := s.CookieGroup(group); rev != preview {
		t.Fatal("routine cookie rotation changed group preview")
	}

	for _, edit := range []func(*Meta){
		func(m *Meta) { m.Name = "renamed" },
		func(m *Meta) { m.Name = "same" },
		func(m *Meta) { m.Notes = "notes" },
		func(m *Meta) { m.Group = "group" },
		func(m *Meta) { m.ProxyURL = new("http://fixture:first@proxy.invalid:8080") },
		func(m *Meta) { m.ProxyURL = new("http://fixture:second@proxy.invalid:8080") },
		func(m *Meta) { m.Email = new("test@example.invalid") },
		func(m *Meta) { m.Tier = "Pro" },
		func(m *Meta) { m.VerificationRequired = true },
		func(m *Meta) { m.AuthUser = "3" },
	} {
		prior, _ := s.Get("a")
		next, err := s.Edit("a", edit)
		if err != nil || next.DeleteRevision() == prior.DeleteRevision() {
			t.Fatalf("profile did not invalidate old review: %v", err)
		}
		if ok, err := s.DeleteChecked("a", prior.DeleteRevision()); ok || !errors.Is(err, ErrDeleteConflict) {
			t.Fatalf("stale confirmation: %v %v", ok, err)
		}
		if ok, err := s.DeleteChecked("a", a.DeleteRevision()); ok || !errors.Is(err, ErrDeleteConflict) {
			t.Fatalf("old profile accepted after reverting: %v %v", ok, err)
		}
		if got, _ := s.Get("a"); got.DeleteRevision() != next.DeleteRevision() {
			t.Fatal("edit returned a stale revision")
		}
	}
	if n, err := s.DeleteCookieGroup(group, preview); n != 0 || !errors.Is(err, ErrCookieGroupChanged) {
		t.Fatalf("stale group: %d %v", n, err)
	}
	if got, _ := s.Get("b"); got.DeleteRevision() != b.DeleteRevision() {
		t.Fatal("unrelated edit invalidated a peer review")
	}
	if _, err := s.ToggleGroup("default", false); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.DeleteChecked("b", b.DeleteRevision()); ok || !errors.Is(err, ErrDeleteConflict) {
		t.Fatalf("batch edit not detected: %v %v", ok, err)
	}
}

func TestAccountDeleteCheckedRetryAndIdenticalReimport(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	group := "together"
	if err := s.Create(Meta{ID: "a", Name: "target", CookieID: &group}, nil); err != nil {
		t.Fatal(err)
	}
	first, _ := s.Get("a")
	members, groupRevision := s.CookieGroup(group)
	if ok, err := s.DeleteChecked("a", first.DeleteRevision()); err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if ok, err := s.DeleteChecked("a", first.DeleteRevision()); err != nil || ok {
		t.Fatalf("replay: %v %v", ok, err)
	}
	if err := s.Create(first, map[string]string{"SID": "replacement"}); err != nil {
		t.Fatal(err)
	}
	next, _ := s.Get("a")
	if current, rev := s.CookieGroup(group); !slices.Equal(members, current) || rev == groupRevision {
		t.Fatal("identical re-import did not get a new group revision")
	}
	if n, err := s.DeleteCookieGroup(group, groupRevision); n != 0 || !errors.Is(err, ErrCookieGroupChanged) {
		t.Fatalf("stale group removed replacement: %d %v", n, err)
	}
	for _, path := range []string{s.registryPath(), filepath.Join(s.Dir(), "a", "meta.json")} {
		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, []byte(next.DeleteRevision())) {
			t.Fatalf("runtime revision on disk: %v", err)
		}
	}
	reopened, err := NewStore(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		store *Store
		rev   string
	}{{s, first.DeleteRevision()}, {reopened, next.DeleteRevision()}, {reopened, first.DeleteRevision()}} {
		if ok, err := test.store.DeleteChecked("a", test.rev); ok || !errors.Is(err, ErrDeleteConflict) {
			t.Fatalf("stale revision deleted replacement: %v %v", ok, err)
		}
	}
	if data, err := reopened.LoadCookies("a"); err != nil || data["SID"] != "replacement" {
		t.Fatal("replacement lost")
	}
}

func TestAccountDeleteCheckedRegistryFailureKeepsIndexAndReview(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"z", "a", "m"} {
		if err := s.Create(Meta{ID: id, Enabled: true}, map[string]string{"SID": "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetActive("m"); err != nil {
		t.Fatal(err)
	}
	m, _ := s.Get("m")
	path := s.registryPath()
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.DeleteChecked("m", m.DeleteRevision()); ok || err == nil {
		t.Fatal("expected registry commit failure")
	}
	if !slices.Equal(s.order, []string{"a", "m", "z"}) || s.ActiveID() != "m" {
		t.Fatal("failed write changed sorted order or active row")
	}
	if cookies, err := s.LoadCookies("m"); err != nil || cookies["SID"] != "fixture" {
		t.Fatal("failed delete lost credentials")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.DeleteChecked("m", m.DeleteRevision()); !ok || err != nil || !slices.Equal(s.order, []string{"a", "z"}) {
		t.Fatalf("retry failed: %v %v", ok, err)
	}
}

func TestAccountDeleteCheckedRacesGroupAndEdit(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cid := "shared"
	for _, id := range []string{"a", "b"} {
		if err := s.Create(Meta{ID: id, CookieID: &cid}, nil); err != nil {
			t.Fatal(err)
		}
	}
	row, _ := s.Get("a")
	_, groupRevision := s.CookieGroup(cid)
	start := make(chan struct{})
	var single bool
	var group int
	var singleErr, groupErr, editErr error
	var wg sync.WaitGroup
	wg.Go(func() { <-start; single, singleErr = s.DeleteChecked("a", row.DeleteRevision()) })
	wg.Go(func() { <-start; group, groupErr = s.DeleteCookieGroup(cid, groupRevision) })
	wg.Go(func() { <-start; _, editErr = s.Edit("a", func(m *Meta) { m.Notes = "updated" }) })
	close(start)
	wg.Wait()
	reopened, err := NewStore(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	rows := reopened.List()
	switch {
	case editErr == nil:
		if single || singleErr != ErrDeleteConflict || group != 0 || groupErr != ErrCookieGroupChanged || len(rows) != 2 || rows[0].Notes != "updated" {
			t.Fatal("stale confirmation overtook a committed edit")
		}
	case editErr != ErrAccountNotFound:
		t.Fatal(editErr)
	case single:
		if singleErr != nil || group != 0 || groupErr != ErrCookieGroupChanged || len(rows) != 1 || rows[0].ID != "b" {
			t.Fatal("group delete used an outdated list after single deletion")
		}
	default:
		if singleErr != nil || group != 2 || groupErr != nil || len(rows) != 0 {
			t.Fatal("group delete did not remove exactly the reviewed group")
		}
	}
}
