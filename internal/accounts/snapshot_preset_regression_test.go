package accounts

import (
	"os"
	"slices"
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
