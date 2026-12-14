package accounts

import (
	"errors"
	"os"
	"testing"
)

func TestAccountActivationSelectionLifetime(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, rev, ok := store.ActiveSelection(); ok || rev != "" {
		t.Fatal("selection without an eligible account")
	}
	for _, id := range []string{"a", "b"} {
		if err := store.Create(Meta{ID: id, Enabled: true}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The first read chooses a fallback. A plain Active read must not consume it.
	read := func() ActivationCheck {
		t.Helper()
		active, rev, ok := store.ActiveSelection()
		target, _ := store.Get("b")
		if !ok || active.ID != "a" || !ValidProfileRevision(rev) {
			t.Fatalf("active %q, revision %q", active.ID, rev)
		}
		return ActivationCheck{Instance: target.EditInstance(), ActiveRevision: rev}
	}
	first := read()
	store.Active()
	edit := func(id string, fn func(*Meta)) {
		t.Helper()
		if _, err := store.Edit(id, fn); err != nil {
			t.Fatal(err)
		}
	}
	edit("a", func(m *Meta) { m.Name = "renamed" })
	edit("b", func(m *Meta) { m.Notes, m.Group = "notes", "group" })
	if first != read() {
		t.Fatal("unrelated profile edit invalidated selection")
	}
	fail := errors.New("prepare failed")
	if _, err := store.ActivateIf("b", &first, func(m Meta) error { return fail }); !errors.Is(err, fail) || read() != first {
		t.Fatalf("failed preparation consumed selection: %v", err)
	}

	reject := func(stale ActivationCheck) {
		t.Helper()
		if _, err := store.ActivateIf("b", &stale, func(Meta) error {
			t.Fatal("prepared a stale target")
			return nil
		}); !errors.Is(err, ErrActivationConflict) {
			t.Fatalf("expected conflict, got %v", err)
		}
	}
	reject(ActivationCheck{})
	edit("b", func(m *Meta) { m.AuthUser = "1" })
	reject(first)
	second := read()
	edit("a", func(m *Meta) { m.AuthUser = "2" })
	reject(second)
	third := read()
	if err := store.ClearActive(); err != nil {
		t.Fatal(err)
	}
	reject(third)
	fourth := read()
	reject(third)
	if err := store.SetActive("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetActive("a"); err != nil {
		t.Fatal(err)
	}
	reject(fourth)
	fifth := read()
	edit("b", func(m *Meta) { m.Enabled = false })
	if _, err := store.ActivateIf("b", &fifth, nil); !errors.Is(err, ErrAccountUnavailable) {
		t.Fatalf("disabled target: %v", err)
	}
	edit("b", func(m *Meta) { m.Enabled, m.VerificationRequired = true, true })
	if _, err := store.ActivateIf("b", &fifth, nil); !errors.Is(err, ErrAccountUnavailable) {
		t.Fatalf("ineligible target: %v", err)
	}
	edit("b", func(m *Meta) { m.VerificationRequired = false })
	if _, err := store.ActivateIf("b", &fifth, nil); err != nil {
		t.Fatal(err)
	}
	_, rev, _ := store.ActiveSelection()
	same := ActivationCheck{Instance: fifth.Instance, ActiveRevision: rev}
	f, err := os.Open(store.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateIf("b", &same, nil); err != nil {
		t.Fatal(err)
	}
	reject(same)
	if after, err := os.Stat(f.Name()); err != nil || !os.SameFile(before, after) {
		t.Fatal("same selection rewrote registry")
	}
}
