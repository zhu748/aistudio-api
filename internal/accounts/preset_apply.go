package accounts

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
)

var presetRevisionPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

var (
	ErrPresetInvalidRevision = errors.New("expected_revision 须为 64 位小写十六进制字符串")
	ErrPresetConflict        = errors.New("未应用预设。方案或账号已变化，同一 ID 也可能是重新导入的账号。请核对账号列表后重新预览。")
	ErrPresetNoTargets       = errors.New("该预设没有匹配的账号，未应用")
)

// PresetApplyPreview describes the complete result and changes for a preset.
// Its revision binds the impact to the account instances in that preview.
// Saved snapshots still match by ID across reimports and store restarts.
type PresetApplyPreview struct {
	PresetID           string   `json:"preset_id"`
	PresetName         string   `json:"preset_name"`
	Revision           string   `json:"revision"`
	EnabledAccountIDs  []string `json:"enabled_account_ids"`
	DisabledAccountIDs []string `json:"disabled_account_ids"`
	EnableIDs          []string `json:"enable_ids"`
	DisableIDs         []string `json:"disable_ids"`
	MissingAccountIDs  []string `json:"missing_account_ids"`
	Blocked            bool     `json:"blocked"`
}

// PreviewPresetApply reads the enabled-set projection without changing the pool.
func (s *Store) PreviewPresetApply(id string) (PresetApplyPreview, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.planPresetApplyLocked(id, true)
}

// ApplyPresetChecked only applies the result the user inspected. The account
// flags, preset lookup, recheck, and write all use one store lock.
func (s *Store) ApplyPresetChecked(id, expectedRevision string) (PresetApplyPreview, error) {
	if !presetRevisionPattern.MatchString(expectedRevision) {
		return PresetApplyPreview{}, ErrPresetInvalidRevision
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	plan, err := s.planPresetApplyLocked(id, true)
	switch {
	case err != nil:
		return PresetApplyPreview{}, err
	case plan.Revision != expectedRevision:
		return PresetApplyPreview{}, ErrPresetConflict
	case plan.Blocked:
		return PresetApplyPreview{}, ErrPresetNoTargets
	}
	if err := s.commitPresetApplyLocked(plan); err != nil {
		return PresetApplyPreview{}, err
	}
	return plan, nil
}

// ApplyPreset applies a preset to accounts without confirmation, for legacy clients.
func (s *Store) ApplyPreset(id string) (enabled, disabled []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	plan, err := s.planPresetApplyLocked(id, false)
	if err != nil {
		return nil, nil, err
	}
	if err := s.commitPresetApplyLocked(plan); err != nil {
		return nil, nil, err
	}
	return plan.EnabledAccountIDs, plan.DisabledAccountIDs, nil
}

func (s *Store) commitPresetApplyLocked(plan PresetApplyPreview) error {
	// The writer needs only changed rows, and still writes in registry order.
	desired := make(map[string]bool, len(plan.EnableIDs)+len(plan.DisableIDs))
	for _, id := range plan.EnableIDs {
		desired[id] = true
	}
	for _, id := range plan.DisableIDs {
		desired[id] = false
	}
	return s.setEnabledLocked(desired)
}

const (
	presetEnableAll   = "enable_all"
	presetDisableAll  = "disable_all"
	presetFilterTier  = "filter_tier"
	presetFilterGroup = "filter_group"
	presetSnapshot    = "snapshot"
)

func (s *Store) planPresetApplyLocked(id string, reviewed bool) (PresetApplyPreview, error) {
	p := s.presets[id]
	if p == nil {
		return PresetApplyPreview{}, ErrPresetNotFound
	}
	plan := PresetApplyPreview{
		PresetID: id, PresetName: cmp.Or(p.Name, id),
		EnableIDs: []string{}, DisableIDs: []string{}, MissingAccountIDs: []string{},
	}
	var accountSet map[string]struct{}
	switch p.Action {
	case presetEnableAll, presetDisableAll, presetFilterTier, presetFilterGroup:
		// These actions ignore AccountIDs entirely.
	default:
		if len(p.AccountIDs) != 0 {
			accountSet = make(map[string]struct{}, len(p.AccountIDs))
			for _, id := range p.AccountIDs {
				accountSet[id] = struct{}{}
			}
		}
	}
	// Every row appears in exactly one result list. Fill one buffer from
	// both ends, then restore ascending order and isolate append capacity.
	results := make([]string, len(s.order))
	plan.EnabledAccountIDs = results[:0]
	disabledStart := len(results)
	instances := sha256.New()
	for _, id := range s.order {
		m := s.accounts[id]
		if m == nil {
			continue
		}
		if reviewed {
			// One fixed-width instance tag per ID in sorted registry
			// order. No second lookup or binding to ordinary edits.
			instances.Write([]byte(m.editInstance))
		}
		if presetMatches(p, accountSet, m) {
			plan.EnabledAccountIDs = append(plan.EnabledAccountIDs, id)
			if !m.Enabled {
				plan.EnableIDs = append(plan.EnableIDs, id)
			}
		} else {
			disabledStart--
			results[disabledStart] = id
			if m.Enabled {
				plan.DisableIDs = append(plan.DisableIDs, id)
			}
		}
	}
	plan.EnabledAccountIDs = slices.Clip(plan.EnabledAccountIDs)
	plan.DisabledAccountIDs = results[disabledStart:]
	slices.Reverse(plan.DisabledAccountIDs)
	if reviewed {
		for id := range accountSet {
			if s.accounts[id] == nil {
				plan.MissingAccountIDs = append(plan.MissingAccountIDs, id)
			}
		}
		slices.Sort(plan.MissingAccountIDs)
		explicitClear := p.Action == presetDisableAll || (p.Action == presetSnapshot && len(p.AccountIDs) == 0)
		plan.Blocked = len(plan.EnabledAccountIDs) == 0 && !explicitClear
		var sum [sha256.Size]byte
		plan.Revision = presetApplyRevision(plan, instances.Sum(sum[:0]))
	}
	return plan, nil
}

func presetMatches(p *Preset, accountSet map[string]struct{}, m *Meta) bool {
	switch p.Action {
	case presetEnableAll:
		return true
	case presetDisableAll:
		return false
	case presetFilterTier:
		return containsFold(p.TargetTiers, m.Tier)
	case presetFilterGroup:
		return containsFold(p.TargetGroups, m.Group)
	case presetSnapshot:
		_, member := accountSet[m.ID]
		return member
	default:
		_, member := accountSet[m.ID]
		return (len(accountSet) == 0 || member) &&
			(len(p.TargetTiers) == 0 || containsFold(p.TargetTiers, m.Tier)) &&
			(len(p.TargetGroups) == 0 || containsFold(p.TargetGroups, m.Group))
	}
}

func containsFold(list []string, value string) bool {
	return slices.ContainsFunc(list, func(candidate string) bool { return strings.EqualFold(candidate, value) })
}

func presetApplyRevision(plan PresetApplyPreview, instances []byte) string {
	hash := sha256.New()
	hash.Write(instances)
	// Frame each string by its byte length and each list by its item
	// count. Names can include the same delimiters as IDs or list entries.
	var size [binary.MaxVarintLen64]byte
	writeString := func(s string) {
		hash.Write(binary.AppendUvarint(size[:0], uint64(len(s))))
		hash.Write([]byte(s))
	}
	writeString(plan.PresetID)
	writeString(plan.PresetName)
	for _, ids := range [...][]string{plan.EnabledAccountIDs, plan.DisabledAccountIDs, plan.EnableIDs, plan.DisableIDs, plan.MissingAccountIDs} {
		hash.Write(binary.AppendUvarint(size[:0], uint64(len(ids))))
		for _, id := range ids {
			writeString(id)
		}
	}
	if plan.Blocked {
		hash.Write([]byte{1})
	} else {
		hash.Write([]byte{0})
	}
	var sum [sha256.Size]byte
	return hex.EncodeToString(hash.Sum(sum[:0]))
}
