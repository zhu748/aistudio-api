package accounts

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestPresetApplyPlanMatchesLegacySelectors(t *testing.T) {
	tests := []struct {
		name   string
		preset Preset
		on     []string
		absent []string
		block  bool
	}{
		{"enable all ignores explicit IDs", Preset{Action: "enable_all", AccountIDs: []string{"absent"}}, []string{"a", "b", "c"}, nil, false},
		{"disable all ignores explicit IDs", Preset{Action: "disable_all", AccountIDs: []string{"absent"}}, nil, nil, false},
		{"tier ignores IDs and group", Preset{Action: "filter_tier", AccountIDs: []string{"absent"}, TargetTiers: []string{"pRO"}, TargetGroups: []string{"other"}}, []string{"a", "b"}, nil, false},
		{"group ignores IDs and tier", Preset{Action: "filter_group", AccountIDs: []string{"absent"}, TargetTiers: []string{"other"}, TargetGroups: []string{"tEAM"}}, []string{"b", "c"}, nil, false},
		{"fallback combines selectors", Preset{Action: "custom", AccountIDs: []string{"z", "a", "b", "z", "e"}, TargetTiers: []string{"pro"}, TargetGroups: []string{"team"}}, []string{"b"}, []string{"e", "z"}, false},
		{"fallback treats no IDs as wildcard", Preset{Action: "custom", TargetTiers: []string{"Pro"}}, []string{"a", "b"}, nil, false},
		{"present but filtered is not missing", Preset{Action: "custom", AccountIDs: []string{"a"}, TargetGroups: []string{"team"}}, nil, nil, true},
		{"missing snapshot targets are deduplicated", Preset{Action: "snapshot", AccountIDs: []string{"z", "z", "d"}}, nil, []string{"d", "z"}, true},
		{"snapshot ignores filters", Preset{Action: "snapshot", AccountIDs: []string{"c", "d"}, TargetGroups: []string{"other"}}, []string{"c"}, []string{"d"}, false},
		{"empty snapshot clears intentionally", Preset{Action: "snapshot"}, nil, nil, false},
		{"tier without matches blocks", Preset{Action: "filter_tier", TargetTiers: []string{"none"}}, nil, nil, true},
		{"group without filters blocks", Preset{Action: "filter_group"}, nil, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range []Meta{
				{ID: "c", Group: "team", Tier: "free", Enabled: true},
				{ID: "b", Group: "TEAM", Tier: "Pro", VerificationRequired: true},
				{ID: "a", Group: "general", Tier: "Pro", Enabled: true},
			} {
				if err := store.Create(m, nil); err != nil {
					t.Fatal(err)
				}
			}
			tt.preset.ID = "p"
			if err := store.SavePreset(tt.preset); err != nil {
				t.Fatal(err)
			}
			p, err := store.PreviewPresetApply("p")
			if err != nil {
				t.Fatal(err)
			}
			var off, enable, disable []string
			for _, id := range []string{"a", "b", "c"} {
				on := slices.Contains(tt.on, id)
				if !on {
					off = append(off, id)
				}
				if on && id == "b" {
					enable = append(enable, id)
				}
				if !on && id != "b" {
					disable = append(disable, id)
				}
			}
			if !slices.Equal(p.EnabledAccountIDs, tt.on) || !slices.Equal(p.DisabledAccountIDs, off) ||
				!slices.Equal(p.EnableIDs, enable) || !slices.Equal(p.DisableIDs, disable) ||
				!slices.Equal(p.MissingAccountIDs, tt.absent) || p.Blocked != tt.block {
				t.Fatalf("unexpected projection: %+v", p)
			}
			// Compatibility: the direct apply still acts on the same selectors
			// and permits empty results, including no-target legacy presets.
			on, gotOff, err := store.ApplyPreset("p")
			if err != nil || !slices.Equal(on, tt.on) || !slices.Equal(gotOff, off) {
				t.Fatalf("legacy result on=%v off=%v err=%v", on, gotOff, err)
			}
		})
	}
}

func TestPresetApplyCheckedRollsBackMetadataAndRegistryFailures(t *testing.T) {
	for _, fault := range []string{"registry.json", "b/meta.json"} {
		t.Run(fault, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"a", "b"} {
				if err := store.Create(Meta{ID: id, Enabled: true}, map[string]string{"SAPISID": "fixture"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.SetActive("a"); err != nil {
				t.Fatal(err)
			}
			if err := store.SavePreset(Preset{ID: "p", Action: "disable_all"}); err != nil {
				t.Fatal(err)
			}
			p, err := store.PreviewPresetApply("p")
			if err != nil {
				t.Fatal(err)
			}
			metaFile := filepath.Join(store.Dir(), "a", "meta.json")
			before, err := os.ReadFile(metaFile)
			if err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(store.Dir(), filepath.FromSlash(fault))
			if err := os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApplyPresetChecked("p", p.Revision); err == nil ||
				errors.Is(err, ErrPresetConflict) || errors.Is(err, ErrPresetNoTargets) {
				t.Fatalf("want write failure, got %v", err)
			}
			after, err := os.ReadFile(metaFile)
			q, planErr := store.PreviewPresetApply("p")
			if err != nil || planErr != nil || !bytes.Equal(before, after) || store.ActiveID() != "a" || q.Revision != p.Revision {
				t.Fatalf("failure changed disk, active account or revision: read=%v preview=%+v err=%v", err, q, planErr)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".saved", path); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApplyPresetChecked("p", p.Revision); err != nil {
				t.Fatal(err)
			}
			reopened, err := NewStore(store.Dir())
			if err != nil {
				t.Fatal(err)
			}
			q, err = reopened.PreviewPresetApply("p")
			if err != nil || reopened.ActiveID() != "" || len(q.EnableIDs)+len(q.DisableIDs)+len(q.EnabledAccountIDs) != 0 {
				t.Fatalf("retry not persisted: preview=%+v err=%v", q, err)
			}
		})
	}
}

func TestPresetApplyBindsPoolInstancesOnlyForConfirmation(t *testing.T) {
	// This snapshot changes two rows, and leaves one enabled and one disabled.
	// Reusing any of those IDs changes the reviewed pool, not the saved preset.
	for _, id := range []string{"enable", "disable", "on", "off"} {
		t.Run(id, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range []Meta{
				{ID: "on", Enabled: true}, {ID: "off"},
				{ID: "disable", Enabled: true}, {ID: "enable"},
			} {
				if err := store.Create(m, nil); err != nil {
					t.Fatal(err)
				}
			}
			preset := Preset{ID: "today", Action: "snapshot", AccountIDs: []string{"enable", "on"}}
			if err := store.SavePreset(preset); err != nil {
				t.Fatal(err)
			}
			preview := func() PresetApplyPreview {
				t.Helper()
				plan, err := store.PreviewPresetApply(preset.ID)
				if err != nil {
					t.Fatal(err)
				}
				return plan
			}
			old := preview()
			row, ok := store.Get(id)
			if !ok {
				t.Fatalf("missing %q", id)
			}
			if err := store.Delete(id); err != nil {
				t.Fatal(err)
			}
			// Supply even the original name, dates and in-process tags.
			if err := store.Create(row, nil); err != nil {
				t.Fatal(err)
			}
			fresh := preview()
			if fresh.Revision == old.Revision {
				t.Fatal("same-ID replacement did not invalidate the confirmation")
			}
			expected := old
			expected.Revision = fresh.Revision
			if !reflect.DeepEqual(expected, fresh) {
				t.Fatalf("expected unchanged projection: before=%+v after=%+v", old, fresh)
			}
			// Appending to a returned list must not corrupt its sibling.
			extra := append(fresh.EnabledAccountIDs, "another")
			if len(extra) != 3 || !slices.Equal(old.DisabledAccountIDs, fresh.DisabledAccountIDs) {
				t.Fatal("append changed disabled IDs")
			}
			before, err := os.Stat(store.registryPath())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApplyPresetChecked(preset.ID, old.Revision); !errors.Is(err, ErrPresetConflict) {
				t.Fatalf("stale confirmation: %v", err)
			}
			after, err := os.Stat(store.registryPath())
			if err != nil || !os.SameFile(before, after) || preview().Revision != fresh.Revision {
				t.Fatal("stale confirmation changed the pool")
			}
			if _, err := store.ApplyPresetChecked(preset.ID, fresh.Revision); err != nil {
				t.Fatal(err)
			}
			reopened, err := NewStore(store.Dir())
			if err != nil {
				t.Fatal(err)
			}
			final, err := reopened.PreviewPresetApply(preset.ID)
			if err != nil || !slices.Equal(final.EnabledAccountIDs, preset.AccountIDs) || len(final.EnableIDs)+len(final.DisableIDs) != 0 {
				t.Fatalf("preset no longer follows saved IDs: %+v %v", final, err)
			}
		})
	}
}

func TestPresetApplyInstanceReassignmentAndRestart(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Create(Meta{ID: "a"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePreset(Preset{ID: "all", Action: "enable_all"}); err != nil {
		t.Fatal(err)
	}
	preview := func() string {
		t.Helper()
		p, err := s.PreviewPresetApply("all")
		if err != nil {
			t.Fatal(err)
		}
		return p.Revision
	}
	before := preview()
	if _, err := s.Edit("a", func(m *Meta) { m.Group, m.Notes, m.Name, m.Tier = "new", "note", "name", "Other" }); err != nil {
		t.Fatal(err)
	}
	if preview() != before {
		t.Fatal("unrelated edits invalidated an all-accounts plan")
	}
	for _, authUser := range []string{"2", "0"} {
		if _, err := s.Edit("a", func(m *Meta) { m.AuthUser = authUser }); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyPresetChecked("all", before); !errors.Is(err, ErrPresetConflict) {
			t.Fatalf("reassigned identity: %v", err)
		}
	}
	before = preview()
	s, err = NewStore(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyPresetChecked("all", before); !errors.Is(err, ErrPresetConflict) {
		t.Fatalf("pre-restart preview: %v", err)
	}
	if _, err := s.ApplyPresetChecked("all", preview()); err != nil {
		t.Fatal(err)
	}
}
