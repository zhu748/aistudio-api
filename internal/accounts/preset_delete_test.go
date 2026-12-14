package accounts

import (
	"errors"
	"os"
	"testing"
)

func TestPresetDeleteRevisionSurvivesFailedWriteNotRestartOrReplacement(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initial, err := s.CreateOrUpdatePreset(Preset{ID: "same", Name: "Night", AccountIDs: []string{"missing"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePresetChecked(initial.ID, ""); !errors.Is(err, ErrDeleteInvalidRevision) {
		t.Fatal("missing version downgraded to legacy delete")
	}
	if err := s.SavePreset(initial); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePresetChecked(initial.ID, initial.DeleteRevision()); !errors.Is(err, ErrPresetDeleteConflict) {
		t.Fatal("copying a preset restored its old revision")
	}
	current, _ := s.GetPreset(initial.ID)
	s, err = NewStore(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePresetChecked(initial.ID, current.DeleteRevision()); !errors.Is(err, ErrPresetDeleteConflict) {
		t.Fatal("confirmation survived restart")
	}
	row, ok := s.GetPreset(initial.ID)
	if !ok || row.AccountIDs[0] != "missing" {
		t.Fatal("unavailable account ID lost")
	}
	path := s.presetsPath()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePresetChecked(row.ID, row.DeleteRevision()); err == nil {
		t.Fatal("delete succeeded without persistence")
	}
	if err := s.SavePreset(row); err == nil {
		t.Fatal("update succeeded without persistence")
	}
	if got := s.Presets(); len(got) != 1 || got[0].DeleteRevision() != row.DeleteRevision() {
		t.Fatal("rollback lost version or ordering")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".old", path); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePresetChecked(row.ID, row.DeleteRevision()); err != nil {
		t.Fatal(err)
	}
}
