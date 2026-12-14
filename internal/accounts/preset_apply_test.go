package accounts

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
