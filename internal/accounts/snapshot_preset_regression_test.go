package accounts

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestCreateSnapshotPresetRollsBackFailedWriteAndPreservesCallerSlice(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := s.Create(Meta{ID: id, Enabled: true}, nil); err != nil {
			t.Fatal(err)
		}
	}
	expected := []string{"b", "a"}
	first, err := s.CreateSnapshotPreset("first", "", expected)
	if err != nil || !slices.Equal(first.AccountIDs, []string{"a", "b"}) || !slices.Equal(expected, []string{"b", "a"}) {
		t.Fatalf("saved %+v from %v: %v", first, expected, err)
	}
	path := s.presetsPath()
	if err := os.Rename(path, path+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSnapshotPreset("blocked", "", expected); err == nil {
		t.Fatal("reported a successful save when rename was blocked")
	}
	if len(s.presetOrder) != 1 || len(s.presets) != 1 || s.presetOrder[0] != first.ID || s.presets[first.ID].Name != first.Name {
		t.Fatalf("the failed snapshot changed preset state: %+v", s.Presets())
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".backup", path); err != nil {
		t.Fatal(err)
	}
	second, err := s.CreateSnapshotPreset("retry", "", expected)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := NewStore(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if got := restored.Presets(); len(got) != 2 {
		t.Fatalf("failed snapshot persisted to disk: %+v", got)
	}
	for _, want := range []Preset{first, second} {
		p, ok := restored.GetPreset(want.ID)
		if !ok || p.Name != want.Name || !slices.Equal(p.AccountIDs, first.AccountIDs) {
			t.Fatalf("bad restored preset: %+v", p)
		}
	}
}

func TestSnapshotReceiptRollbackAndPresetIndex(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"z", "a", "m", "m"} {
		if err := s.SavePreset(Preset{ID: id, Name: "initial"}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(store *Store, ids ...string) {
		t.Helper()
		rows := store.Presets()
		if len(rows) != len(ids) {
			t.Fatalf("expected %v, got %+v", ids, rows)
		}
		for i, id := range ids {
			if rows[i].ID != id {
				t.Fatalf("expected %v, got %+v", ids, rows)
			}
		}
	}
	check(s, "a", "m", "z")
	// Force the atomic rename to fail for create, update and delete.
	path := s.presetsPath()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("1", 32)
	snapshot := func() (Preset, error) {
		return s.CreateSnapshotPresetOnce("", "same", []string{}, key)
	}
	if _, err := snapshot(); err == nil ||
		s.SavePreset(Preset{ID: "a", Name: "new"}) == nil || s.DeletePreset("m") == nil {
		t.Fatal("write failure not reported")
	}
	check(s, "a", "m", "z")
	if p, ok := s.GetPreset("a"); !ok || p.Name != "initial" {
		t.Fatalf("failed update changed stored value: %+v", p)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".old", path); err != nil {
		t.Fatal(err)
	}
	p, err := snapshot()
	if err != nil || p.ID != "preset_"+key {
		t.Fatalf("retry failed: %+v %v", p, err)
	}
	if replay, err := snapshot(); err != nil || replay.Name != p.Name || replay.ID != p.ID {
		t.Fatalf("replay with default name failed: %+v %v", replay, err)
	}
	check(s, "a", "m", p.ID, "z")
	if err := s.DeletePreset("m"); err != nil {
		t.Fatal(err)
	}
	check(s, "a", p.ID, "z")
	restored, err := NewStore(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	check(restored, "a", p.ID, "z")
	// Even a matching ID and payload do not authorize replacing a system preset.
	p.IsSystem = true
	if err := s.SavePreset(p); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot(); !errors.Is(err, ErrSnapshotKeyConflict) {
		t.Fatalf("accepted a reserved ID: %v", err)
	}
}
