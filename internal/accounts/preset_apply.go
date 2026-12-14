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
	ErrPresetConflict        = errors.New("预设应用结果已变化，请重新预览后再确认")
	ErrPresetNoTargets       = errors.New("该预设没有匹配的账号，未应用")
)

// PresetApplyPreview describes the complete result and changes for a preset.
// Its revision is based on the impact shown to the user, not on other fields
// (such as account notes, credentials, or preset timestamps).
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
		EnabledAccountIDs: []string{}, DisabledAccountIDs: []string{},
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
	// s.order is already sorted; do not clone account metadata for a plan.
	for _, id := range s.order {
		m := s.accounts[id]
		if m == nil {
			continue
		}
		if presetMatches(p, accountSet, m) {
			plan.EnabledAccountIDs = append(plan.EnabledAccountIDs, id)
			if !m.Enabled {
				plan.EnableIDs = append(plan.EnableIDs, id)
			}
		} else {
			plan.DisabledAccountIDs = append(plan.DisabledAccountIDs, id)
			if m.Enabled {
				plan.DisableIDs = append(plan.DisableIDs, id)
			}
		}
	}
	if reviewed {
		for id := range accountSet {
			if s.accounts[id] == nil {
				plan.MissingAccountIDs = append(plan.MissingAccountIDs, id)
			}
		}
		slices.Sort(plan.MissingAccountIDs)
		explicitClear := p.Action == presetDisableAll || (p.Action == presetSnapshot && len(p.AccountIDs) == 0)
		plan.Blocked = len(plan.EnabledAccountIDs) == 0 && !explicitClear
		plan.Revision = presetApplyRevision(plan)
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

func presetApplyRevision(plan PresetApplyPreview) string {
	hash := sha256.New()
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
