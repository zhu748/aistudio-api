// Package accounts implements the credential store, cookie parsing and probes.
package accounts

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/logging"
	"aistudioapi/internal/transport"
)

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneMeta(m *Meta) Meta {
	if m == nil {
		return Meta{}
	}
	cp := *m
	cp.Email = cloneStringPtr(m.Email)
	cp.LastUsed = cloneStringPtr(m.LastUsed)
	cp.CookieID = cloneStringPtr(m.CookieID)
	cp.TierCheckedAt = cloneFloatPtr(m.TierCheckedAt)
	cp.LastRotatedAt = cloneFloatPtr(m.LastRotatedAt)
	cp.ProxyURL = cloneStringPtr(m.ProxyURL)
	return cp
}

func clonePreset(p *Preset) Preset {
	if p == nil {
		return Preset{}
	}
	cp := *p
	cp.AccountIDs = slices.Clone(p.AccountIDs)
	cp.TargetTiers = slices.Clone(p.TargetTiers)
	cp.TargetGroups = slices.Clone(p.TargetGroups)
	return cp
}

// Meta is the account metadata record.
type Meta struct {
	// Process-local; never serialized as part of metadata or credentials.
	deleteRevision       string
	groupRevision        string
	editInstance         string
	edits                *FieldEdits
	Source               string   `json:"source,omitempty"`
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	Email                *string  `json:"email"`
	CreatedAt            string   `json:"created_at"`
	LastUsed             *string  `json:"last_used"`
	AuthUser             string   `json:"auth_user"`
	CookieID             *string  `json:"cookie_id"`
	Tier                 string   `json:"tier"`
	TierCheckedAt        *float64 `json:"tier_checked_at"`
	LastRotatedAt        *float64 `json:"last_rotated_at"`
	Enabled              bool     `json:"enabled"`
	Group                string   `json:"group"`
	Notes                string   `json:"notes"`
	ProxyURL             *string  `json:"proxy_url"`
	VerificationRequired bool     `json:"verification_required"`
}

// DeleteRevision identifies this incarnation of the account and its saved
// profile. A re-import with the same ID, fields and creation time is a new
// target. Scheduler activity and routine cookie rotation are not profile edits.
func (m Meta) DeleteRevision() string { return m.deleteRevision }

// GroupRevision changes on a new incarnation or move (even a move back),
// but not on unrelated edits such as a rename, note or enablement change.
func (m Meta) GroupRevision() string { return m.groupRevision }

// FieldEdits is sparse: an untouched field inherits the instance tag. Tags
// change even on A→B→A, without disclosing a hash of the original value.
type FieldEdits struct {
	Name  string `json:"name_edit,omitempty"`
	Notes string `json:"notes_edit,omitempty"`
	Proxy string `json:"proxy_edit,omitempty"`
}

// EditInstance is stable across edits to the same underlying account.
func (m Meta) EditInstance() string { return m.editInstance }

// FieldEdits returns detached overrides only for previously edited rows.
func (m Meta) FieldEdits() *FieldEdits {
	if m.edits == nil {
		return nil
	}
	fields := *m.edits
	return &fields
}

func (m Meta) EditRevision(field string) string {
	var edits FieldEdits
	if m.edits != nil {
		edits = *m.edits
	}
	switch field {
	case "name":
		return cmp.Or(edits.Name, m.editInstance)
	case "notes":
		return cmp.Or(edits.Notes, m.editInstance)
	case "proxy_url":
		return cmp.Or(edits.Proxy, m.editInstance)
	default:
		return ""
	}
}

// ValidProfileRevision checks the token format shared by checked account edits.
func ValidProfileRevision(revision string) bool { return hex128Pattern.MatchString(revision) }

// DisplayName identifies an account by email when available.
func (m Meta) DisplayName() string {
	if m.Email != nil {
		if email := strings.TrimSpace(*m.Email); email != "" {
			return email
		}
	}
	if name := strings.TrimSpace(m.Name); name != "" {
		return name
	}
	return m.ID
}

// Preset is an account scheduling preset.
type Preset struct {
	deleteRevision string   // process-local, never part of the snapshot receipt or disk format
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	Action         string   `json:"action"`
	AccountIDs     []string `json:"account_ids"`
	TargetTiers    []string `json:"target_tiers"`
	TargetGroups   []string `json:"target_groups"`
	IsSystem       bool     `json:"is_system"`
	CreatedAt      string   `json:"created_at"`
	UpdatedAt      string   `json:"updated_at"`
}

// DeleteRevision binds a confirmation to this stored copy. Request IDs,
// timestamps and even the entire snapshot contents can repeat after deletion.
func (p *Preset) DeleteRevision() string {
	if p.IsSystem {
		return ""
	}
	return p.deleteRevision
}

// Store is the on-disk account store.
type credentialHealth struct {
	info   os.FileInfo
	usable bool
}
type Store struct {
	healthMu    sync.Mutex
	health      map[string]credentialHealth
	mu          sync.RWMutex
	dir         string
	accounts    map[string]*Meta // immutable after publication; updates replace the pointer
	order       []string
	activeID    string
	selection   string // process-local version of the selection, not the account profile
	presets     map[string]*Preset
	presetOrder []string
	editEpoch   string
	editSeq     uint64
}

// Called only at initialization or under mu. A random store epoch prevents
// replay after a restart, and a sequence distinguishes even identical imports.
// The common prefix compresses on pooled list reads. This is not an auth token.
func (s *Store) nextProfileRevision() string {
	s.editSeq++
	return fmt.Sprintf("%s%016x", s.editEpoch, s.editSeq)
}

// A new account target invalidates all prior confirmations, even when an
// identical Meta (including its old process-local tags) was supplied.
func (s *Store) resetEditTarget(m *Meta) {
	m.deleteRevision = s.nextProfileRevision()
	m.groupRevision = m.deleteRevision
	m.editInstance, m.edits = m.deleteRevision, nil
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9._@-]+$`)
var hex128Pattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

var (
	ErrPresetNotFound        = errors.New("预设方案不存在")
	ErrPresetSystem          = errors.New("系统预设不能删除")
	ErrPresetDeleteConflict  = errors.New("方案已变化，未删除。请重新核对后再操作。")
	ErrAccountNotFound       = errors.New("账号不存在")
	ErrDeleteInvalidRevision = errors.New("expected_revision 须为 32 位小写十六进制字符串")
	ErrDeleteConflict        = errors.New("子账号已变化，未删除。请核对最新资料后重新确认。")
	ErrActivationConflict    = errors.New("活跃账号或目标账号已变化，未切换。请核对最新账号后再激活。")
	ErrAccountUnavailable    = errors.New("账号已禁用或需要验证，无法切换为活跃账号")
	ErrCookiesChanged        = errors.New("账号 Cookie 已变化，请重试")
	ErrAccountProbeStale     = errors.New("探测期间账号已更新，请重新探测")
	ErrCookieGroupChanged    = errors.New("凭据组成员或资料已变化，未删除。请重新核对。")
	ErrGroupChanged          = errors.New("账号所属分组已变化，请核对后再保存")
	ErrSnapshotConflict      = errors.New("已启用账号名单已变化，请核对后再保存")
	ErrSnapshotInvalidIDs    = errors.New("预期账号名单须包含有效且不重复的账号 ID")
	ErrSnapshotInvalidKey    = errors.New("request_id 须为 32 位小写十六进制字符串")
	ErrSnapshotKeyConflict   = errors.New("本次保存标识已用于其他方案，请核对方案列表后重新打开保存窗口")
)

// IsValidAccountID validates an account ID and blocks path traversal tokens.
func IsValidAccountID(id string) bool {
	if id == "" || id == "." || id == ".." || strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) {
		return false
	}
	return idPattern.MatchString(id)
}

// NewStore opens (or initializes) the account directory.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		dir = "data/accounts"
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		dir: dir, accounts: map[string]*Meta{}, presets: map[string]*Preset{},
		health: map[string]credentialHealth{}, editEpoch: randomHex(16),
	}
	cleanupStaleTempFiles(dir)
	if err := s.loadRegistry(); err != nil {
		return nil, err
	}
	if err := s.loadPresets(); err != nil {
		return nil, err
	}
	return s, nil
}

func cleanupStaleTempFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(dir, name)
		if entry.IsDir() {
			subEntries, err := os.ReadDir(full)
			if err != nil {
				continue
			}
			for _, sub := range subEntries {
				if !sub.IsDir() && strings.HasPrefix(sub.Name(), ".") && strings.Contains(sub.Name(), ".tmp-") {
					_ = os.Remove(filepath.Join(full, sub.Name()))
				}
			}
			continue
		}
		if strings.HasPrefix(name, ".") && strings.Contains(name, ".tmp-") {
			_ = os.Remove(full)
		}
	}
}

// Dir returns the store directory.
func (s *Store) Dir() string { return s.dir }

func (s *Store) registryPath() string { return filepath.Join(s.dir, "registry.json") }
func (s *Store) presetsPath() string  { return filepath.Join(s.dir, "presets.json") }

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return fmt.Errorf("empty JSON document")
	}
	return json.Unmarshal(b, v)
}

// AtomicWriteJSON writes JSON atomically with 0600 permissions.
func AtomicWriteJSON(path string, v any, compact bool) error {
	var data []byte
	var err error
	if compact {
		data, err = json.Marshal(v)
	} else {
		data, err = json.MarshalIndent(v, "", "  ")
	}
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		f.Close()
	}
	return nil
}

func (s *Store) loadRegistry() error {
	path := s.registryPath()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s.checkQuarantine("registry")
		}
		return err
	}
	var doc *struct {
		Accounts        map[string]map[string]any `json:"accounts"`
		ActiveAccountID *string                   `json:"active_account_id"`
	}
	if err := json.Unmarshal(b, &doc); err != nil || doc == nil {
		return s.quarantineError(path, "registry", err)
	}
	for id, raw := range doc.Accounts {
		if raw == nil {
			continue
		}
		meta, err := metaFromMap(id, raw)
		if err != nil {
			continue
		}
		s.resetEditTarget(meta)
		s.accounts[meta.ID] = meta
		s.order = append(s.order, meta.ID)
	}
	sort.Strings(s.order)
	if doc.ActiveAccountID != nil && IsValidAccountID(*doc.ActiveAccountID) {
		s.activeID = *doc.ActiveAccountID
	}
	return nil
}

func (s *Store) loadPresets() error {
	path := s.presetsPath()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s.checkQuarantine("presets")
		}
		return err
	}
	var doc map[string]map[string]any
	if err := json.Unmarshal(b, &doc); err != nil || doc == nil {
		return s.quarantineError(path, "presets", err)
	}
	for id, raw := range doc {
		if raw == nil || !IsValidAccountID(id) {
			continue
		}
		p := presetFromMap(id, raw)
		p.deleteRevision = s.nextProfileRevision()
		s.presets[id] = p
		s.presetOrder = append(s.presetOrder, id)
	}
	sort.Strings(s.presetOrder)
	return nil
}

// A missing primary file is not a fresh installation when either the Python
// baseline or the Go gateway has already quarantined it. A restored primary
// file takes precedence, so operators never need to delete their backup.
func (s *Store) checkQuarantine(kind string) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		goMarker := strings.HasPrefix(name, "."+kind+".corrupt.")
		pythonRegistry := kind == "registry" && strings.HasPrefix(name, "registry.corrupt.")
		pythonPreset := kind == "presets" && strings.HasPrefix(name, ".corrupt.") && strings.HasSuffix(name, ".presets.json")
		if goMarker || pythonRegistry || pythonPreset {
			return fmt.Errorf("%s.json is missing after quarantine; restore it before restarting", kind)
		}
	}
	return nil
}

func (s *Store) quarantineError(path, kind string, cause error) error {
	if cause == nil {
		cause = errors.New("expected a JSON object")
	}
	// Reserve a unique name. Never replace an earlier quarantined copy.
	tmp, err := os.CreateTemp(s.dir, "."+kind+".corrupt.*.json")
	if err == nil {
		backup := tmp.Name()
		err = tmp.Close()
		if err == nil {
			err = os.Rename(path, backup)
		}
		if err != nil {
			_ = os.Remove(backup)
		}
	}
	if err != nil {
		return fmt.Errorf("%s.json is corrupt (%v); quarantine failed: %w", kind, cause, err)
	}
	return fmt.Errorf("%s.json is corrupt and has been quarantined; restore it before restarting: %w", kind, cause)
}

func metaFromMap(id string, raw map[string]any) (*Meta, error) {
	m := &Meta{ID: id, AuthUser: "0", Tier: "Free", Enabled: true, Group: "default"}
	if v, ok := raw["id"].(string); ok && v != "" {
		m.ID = v
	}
	m.Source, _ = raw["source"].(string)
	m.Name, _ = raw["name"].(string)
	m.CreatedAt, _ = raw["created_at"].(string)
	if v, ok := raw["email"].(string); ok {
		m.Email = &v
	}
	if v, ok := raw["last_used"].(string); ok {
		m.LastUsed = &v
	}
	if v, ok := raw["auth_user"].(string); ok && v != "" {
		m.AuthUser = v
	}
	if v, ok := raw["cookie_id"].(string); ok {
		m.CookieID = &v
	}
	if v, ok := raw["tier"].(string); ok && v != "" {
		m.Tier = v
	}
	if v, ok := raw["tier_checked_at"].(float64); ok {
		m.TierCheckedAt = &v
	}
	if v, ok := raw["last_rotated_at"].(float64); ok {
		m.LastRotatedAt = &v
	}
	if v, ok := raw["enabled"].(bool); ok {
		m.Enabled = v
	}
	if v, ok := raw["group"].(string); ok && strings.TrimSpace(v) != "" {
		m.Group = strings.TrimSpace(v)
	}
	m.Notes, _ = raw["notes"].(string)
	if v, ok := raw["proxy_url"].(string); ok && v != "" {
		m.ProxyURL = &v
	}
	if v, ok := raw["verification_required"].(bool); ok {
		m.VerificationRequired = v
	}
	if !IsValidAccountID(m.ID) {
		return nil, fmt.Errorf("invalid account id")
	}
	return m, nil
}

const unnamedPreset = "未命名预设"

func presetFromMap(id string, raw map[string]any) *Preset {
	p := &Preset{
		ID:           id,
		Name:         unnamedPreset,
		Action:       "snapshot",
		AccountIDs:   []string{},
		TargetTiers:  []string{},
		TargetGroups: []string{},
	}
	if v, ok := raw["name"].(string); ok && v != "" {
		p.Name = v
	}
	p.Description, _ = raw["description"].(string)
	if v, ok := raw["action"].(string); ok && v != "" {
		p.Action = v
	}
	if list := stringSlice(raw["account_ids"]); list != nil {
		p.AccountIDs = list
	}
	if list := stringSlice(raw["target_tiers"]); list != nil {
		p.TargetTiers = list
	}
	if list := stringSlice(raw["target_groups"]); list != nil {
		p.TargetGroups = list
	}
	p.IsSystem, _ = raw["is_system"].(bool)
	p.CreatedAt, _ = raw["created_at"].(string)
	p.UpdatedAt, _ = raw["updated_at"].(string)
	return p
}

func stringSlice(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (s *Store) saveRegistryLocked() error {
	doc := map[string]any{"accounts": s.accounts}
	if s.activeID != "" {
		doc["active_account_id"] = s.activeID
	} else {
		doc["active_account_id"] = nil
	}
	return AtomicWriteJSON(s.registryPath(), doc, true)
}

func (s *Store) savePresetsLocked() error {
	return AtomicWriteJSON(s.presetsPath(), s.presets, true)
}

// List returns all accounts in registry order.
func (s *Store) List() []Meta {
	return listAccounts(s, cloneMeta)
}

// ProjectList builds a derived list without an intermediate []Meta. Store
// entries are replaced, never mutated in place. Capture the ordered pointers
// under RLock, then clone for the caller and do any masking/hashing unlocked.
func ProjectList[T any](s *Store, project func(Meta) T) []T {
	snapshot := listAccounts(s, func(m *Meta) *Meta { return m })
	out := make([]T, len(snapshot))
	for i, m := range snapshot {
		out[i] = project(cloneMeta(m))
	}
	return out
}

// HealthMeta contains just the account flags used by the dashboard and
// readiness probes, without copying profile and credential metadata.
type HealthMeta struct {
	ID                   string
	Enabled              bool
	VerificationRequired bool
}

// HealthMeta extracts the same flags from a full account report.
func (m *Meta) HealthMeta() HealthMeta {
	return HealthMeta{ID: m.ID, Enabled: m.Enabled, VerificationRequired: m.VerificationRequired}
}

// HealthList snapshots health inputs in registry order.
func (s *Store) HealthList() []HealthMeta {
	return listAccounts(s, (*Meta).HealthMeta)
}

// Label is the account identity shown in request filters.
type Label struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Labels takes the same snapshot as List without copying unrelated metadata.
func (s *Store) Labels() []Label {
	return listAccounts(s, func(m *Meta) Label {
		return Label{ID: m.ID, Name: m.DisplayName()}
	})
}

func listAccounts[T any](s *Store, project func(*Meta) T) []T {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]T, 0, len(s.order))
	for _, id := range s.order {
		if m, ok := s.accounts[id]; ok {
			out = append(out, project(m))
		}
	}
	return out
}

// Get returns a copy of one account.
func (s *Store) Get(id string) (Meta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.accounts[id]
	if !ok {
		return Meta{}, false
	}
	return cloneMeta(m), true
}

// Active returns the active account, repairing it if disabled or awaiting verification.
func (s *Store) Active() (Meta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLocked()
}

// ActiveSelection returns the selection and its revision from the same read.
// Only console reads need a revision; ordinary Active calls don't allocate one.
func (s *Store) ActiveSelection() (Meta, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.activeLocked()
	if !ok {
		return Meta{}, "", false
	}
	if s.selection == "" {
		s.selection = s.nextProfileRevision()
	}
	return m, s.selection, true
}

func (s *Store) activeLocked() (Meta, bool) {
	if m, ok := s.accounts[s.activeID]; ok && m.Enabled && !m.VerificationRequired {
		return cloneMeta(m), true
	}
	for _, id := range s.order {
		if m := s.accounts[id]; m != nil && m.Enabled && !m.VerificationRequired {
			s.activeID = id
			s.selection = ""
			if err := s.saveRegistryLocked(); err != nil {
				logging.Warning("accounts", "saving fallback active account: %v", err)
			}
			return cloneMeta(m), true
		}
	}
	return Meta{}, false
}

// SetActive changes the active account.
func (s *Store) SetActive(id string) error {
	_, err := s.Activate(id, nil)
	return err
}

// Activate validates and prepares an eligible account before persisting the switch.
// prepare runs under the store lock and must not call methods that lock the store.
func (s *Store) Activate(id string, prepare func(Meta) error) (Meta, error) {
	return s.ActivateIf(id, nil, prepare)
}

type ActivationCheck struct {
	Instance       string
	ActiveRevision string
}

// ActivateIf checks the displayed selection and the target instance under the
// same lock as preparation and commit. A nil check keeps legacy semantics.
func (s *Store) ActivateIf(id string, check *ActivationCheck, prepare func(Meta) error) (Meta, error) {
	if !IsValidAccountID(id) {
		return Meta{}, fmt.Errorf("invalid account id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.accounts[id]
	if check != nil {
		active := s.accounts[s.activeID]
		if !ok || check.Instance == "" || check.Instance != m.editInstance ||
			active == nil || !active.Enabled || active.VerificationRequired ||
			check.ActiveRevision == "" || check.ActiveRevision != s.selection {
			return Meta{}, ErrActivationConflict
		}
	}
	if !ok {
		return Meta{}, ErrAccountNotFound
	}
	if !m.Enabled || m.VerificationRequired {
		return Meta{}, ErrAccountUnavailable
	}
	meta := cloneMeta(m)
	if prepare != nil {
		if err := prepare(meta); err != nil {
			return Meta{}, err
		}
	}
	if s.activeID != id {
		prev := s.activeID
		s.activeID = id
		if err := s.saveRegistryLocked(); err != nil {
			s.activeID = prev
			return Meta{}, err
		}
	}
	// Also consume a same-account selection, without rewriting the registry.
	s.selection = ""
	return meta, nil
}

// ClearActive clears the active account.
func (s *Store) ClearActive() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.activeID
	s.activeID = ""
	if err := s.saveRegistryLocked(); err != nil {
		s.activeID = prev
		return err
	}
	return nil
}

// ActiveID returns the active id.
func (s *Store) ActiveID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeID
}

// Create inserts a new account with cookies.
func (s *Store) Create(meta Meta, cookies map[string]string) error {
	if !IsValidAccountID(meta.ID) {
		return fmt.Errorf("invalid account id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createLocked(meta, cookies)
}

func (s *Store) createLocked(meta Meta, cookies map[string]string) error {
	if _, exists := s.accounts[meta.ID]; exists {
		return fmt.Errorf("账号已存在")
	}
	meta = cloneMeta(&meta)
	s.resetEditTarget(&meta)
	if meta.Source == "" {
		meta.Source = "manual"
	}
	if meta.CreatedAt == "" {
		meta.CreatedAt = time.Now().UTC().Format("2006-01-02 15:04:05")
	}
	if meta.AuthUser == "" {
		meta.AuthUser = "0"
	}
	if meta.Tier == "" {
		meta.Tier = "Free"
	}
	if meta.Group == "" {
		meta.Group = "default"
	}
	if err := s.saveAuth(meta.ID, cookies); err != nil {
		return err
	}
	if err := s.writeMeta(&meta); err != nil {
		_ = os.RemoveAll(filepath.Join(s.dir, meta.ID))
		return err
	}
	prevOrder := append([]string(nil), s.order...)
	s.accounts[meta.ID] = &meta
	s.order = append(s.order, meta.ID)
	sort.Strings(s.order)
	if err := s.saveRegistryLocked(); err != nil {
		delete(s.accounts, meta.ID)
		s.order = prevOrder
		_ = os.RemoveAll(filepath.Join(s.dir, meta.ID))
		return err
	}
	return nil
}

// Update replaces metadata.
func (s *Store) Update(meta Meta) error {
	_, err := s.Edit(meta.ID, func(current *Meta) { *current = cloneMeta(&meta) })
	return err
}

// Edit updates fields against the latest account metadata.
func (s *Store) Edit(id string, edit func(*Meta)) (Meta, error) {
	meta, _, err := s.EditIfChanged(id, func(m *Meta) (bool, error) {
		edit(m)
		return true, nil
	})
	return meta, err
}

// EditIfChanged evaluates the condition and saves the edit under the same lock.
// Returning false or an error discards the candidate without touching disk.
func (s *Store) EditIfChanged(id string, edit func(*Meta) (bool, error)) (Meta, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.accounts[id]
	if old == nil {
		return Meta{}, false, ErrAccountNotFound
	}
	meta := cloneMeta(old)
	changed, err := edit(&meta)
	if err != nil {
		return Meta{}, false, err
	}
	if !changed {
		return cloneMeta(old), false, nil
	}
	meta.ID = id
	meta.Source = old.Source
	stored := cloneMeta(&meta)
	if err := s.saveMetaLocked(stored, old); err != nil {
		return Meta{}, false, err
	}
	return cloneMeta(s.accounts[id]), true, nil
}

func sameString(x, y *string) bool {
	return x == y || x != nil && y != nil && *x == *y
}

func sameEditTarget(a, b *Meta) bool {
	return a.Source == b.Source && a.CreatedAt == b.CreatedAt &&
		a.AuthUser == b.AuthUser && sameString(a.CookieID, b.CookieID)
}

// Advance only the affected revisions, sharing one tag for simultaneous
// changes. An immutable pointer keeps ordinary Meta snapshots small.
func (s *Store) advanceEditRevisions(meta, old *Meta) {
	if !sameEditTarget(meta, old) {
		s.resetEditTarget(meta)
		return
	}
	meta.deleteRevision, meta.groupRevision = old.deleteRevision, old.groupRevision
	meta.editInstance, meta.edits = old.editInstance, old.edits
	name, notes, proxy := meta.Name != old.Name, meta.Notes != old.Notes, !sameString(meta.ProxyURL, old.ProxyURL)
	group := meta.Group != old.Group
	if !name && !notes && !proxy && !group && meta.Enabled == old.Enabled &&
		meta.VerificationRequired == old.VerificationRequired && meta.Tier == old.Tier && sameString(meta.Email, old.Email) {
		return
	}
	revision := s.nextProfileRevision()
	meta.deleteRevision = revision
	if group {
		meta.groupRevision = revision
	}
	if name || notes || proxy {
		edits := old.FieldEdits()
		if edits == nil {
			edits = &FieldEdits{}
		}
		if name {
			edits.Name = revision
		}
		if notes {
			edits.Notes = revision
		}
		if proxy {
			edits.Proxy = revision
		}
		meta.edits = edits
	}
}

func (s *Store) saveMetaLocked(meta Meta, old *Meta) error {
	if meta.CreatedAt == "" {
		meta.CreatedAt = old.CreatedAt
	}
	s.advanceEditRevisions(&meta, old)
	if err := s.writeMeta(&meta); err != nil {
		return err
	}
	s.accounts[meta.ID] = &meta
	if err := s.saveRegistryLocked(); err != nil {
		s.accounts[meta.ID] = old
		return errors.Join(err, s.writeMeta(old))
	}
	if meta.ID == s.activeID && (meta.editInstance != old.editInstance || !meta.Enabled || meta.VerificationRequired) {
		s.selection = ""
	}
	return nil
}

// Delete removes an account and its files for legacy callers.
func (s *Store) Delete(id string) error {
	return s.deleteAccount(id, "")
}

// DeleteChecked compares and removes under one lock. An absent target is
// already gone, not proof that this caller deleted it. Never replay a delete
// against a replacement, even if the caller missed the original receipt.
func (s *Store) DeleteChecked(id, expectedRevision string) (bool, error) {
	if !ValidProfileRevision(expectedRevision) {
		return false, ErrDeleteInvalidRevision
	}
	err := s.deleteAccount(id, expectedRevision)
	if err == ErrAccountNotFound {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) deleteAccount(id, expectedRevision string) error {
	if !IsValidAccountID(id) {
		return fmt.Errorf("invalid account id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	account := s.accounts[id]
	if account == nil {
		return ErrAccountNotFound
	}
	if expectedRevision != "" && account.deleteRevision != expectedRevision {
		return ErrDeleteConflict
	}
	prevActive := s.activeID
	delete(s.accounts, id)
	if s.activeID == id {
		s.activeID = ""
	}
	if err := s.saveRegistryLocked(); err != nil {
		s.accounts[id] = account
		s.activeID = prevActive
		return err
	}
	// Registry serialization does not use the sorted index. Change it only
	// after the commit, avoiding a full copy on every delete.
	if i, found := slices.BinarySearch(s.order, id); found {
		s.order = slices.Delete(s.order, i, i+1)
	}
	s.removeAccountFilesLocked(id)
	return nil
}

func (s *Store) removeAccountFilesLocked(id string) {
	s.healthMu.Lock()
	delete(s.health, id)
	s.healthMu.Unlock()
	if err := os.RemoveAll(filepath.Join(s.dir, id)); err != nil {
		logging.Warning("accounts", "failed to clean up deleted account %s: %v", id, err)
	}
}

// EffectiveCookieGroupID returns the canonical cookie group identifier for m.
func EffectiveCookieGroupID(m Meta) string {
	if m.CookieID != nil && strings.TrimSpace(*m.CookieID) != "" {
		return strings.TrimSpace(*m.CookieID)
	}
	if len(m.CreatedAt) >= 16 {
		return "cookie_" + m.CreatedAt[:16]
	}
	return "cookie_" + m.ID
}

// CookieGroupMember is the identity shown in a deletion preview.
type CookieGroupMember struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s *Store) cookieGroupLocked(cookieID string) ([]CookieGroupMember, string) {
	members := []CookieGroupMember{}
	hash := sha256.New()
	for _, id := range s.order {
		m := s.accounts[id]
		if m == nil || EffectiveCookieGroupID(*m) != cookieID {
			continue
		}
		members = append(members, CookieGroupMember{ID: id, Name: m.Name})
		// Bind the preview to the records, not just names that can be
		// reused. Revisions are fixed-length tags; IDs cannot contain NUL.
		fmt.Fprintf(hash, "%s\x00%s", id, m.deleteRevision)
	}
	return members, hex.EncodeToString(hash.Sum(nil))
}

// CookieGroup returns a deletion preview and its membership revision.
func (s *Store) CookieGroup(cookieID string) ([]CookieGroupMember, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cookieGroupLocked(cookieID)
}

// DeleteCookieGroup checks the preview and removes all its members in one registry update.
func (s *Store) DeleteCookieGroup(cookieID, expectedRevision string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	members, currentRevision := s.cookieGroupLocked(cookieID)
	if currentRevision != expectedRevision {
		return 0, ErrCookieGroupChanged
	}
	if len(members) == 0 {
		return 0, nil
	}
	previousActive := s.activeID
	removed := make(map[string]*Meta, len(members))
	for _, member := range members {
		removed[member.ID] = s.accounts[member.ID]
		delete(s.accounts, member.ID)
	}
	if removed[s.activeID] != nil {
		s.activeID = ""
	}
	if err := s.saveRegistryLocked(); err != nil {
		maps.Copy(s.accounts, removed)
		s.activeID = previousActive
		return 0, err
	}
	s.order = slices.DeleteFunc(s.order, func(id string) bool { return removed[id] != nil })
	for _, member := range members {
		s.removeAccountFilesLocked(member.ID)
	}
	return len(members), nil
}

// AuthPath returns the auth.json path (empty for invalid account IDs).
func (s *Store) AuthPath(id string) string {
	if !IsValidAccountID(id) {
		return ""
	}
	return filepath.Join(s.dir, id, "auth.json")
}

func (s *Store) saveAuth(id string, merged map[string]string) error {
	type cookieEntry struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	entries := make([]cookieEntry, 0, len(merged))
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		entries = append(entries, cookieEntry{k, merged[k]})
	}
	return AtomicWriteJSON(s.AuthPath(id), map[string]any{"cookies": entries}, true)
}

func (s *Store) writeMeta(meta *Meta) error {
	if !IsValidAccountID(meta.ID) {
		return fmt.Errorf("invalid account id")
	}
	return AtomicWriteJSON(filepath.Join(s.dir, meta.ID, "meta.json"), meta, true)
}

func (s *Store) loadCookiesLocked(id string) (map[string]string, error) {
	if !IsValidAccountID(id) {
		return nil, fmt.Errorf("invalid account id")
	}
	return LoadCookiesFromAuthFile(s.AuthPath(id))
}

// LoadCookies reads an account's cookies under a read lock.
func (s *Store) LoadCookies(id string) (map[string]string, error) {
	if !IsValidAccountID(id) {
		return nil, fmt.Errorf("invalid account id")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadCookiesLocked(id)
}

// CredentialsReady caches only the result of decoding a particular auth file.
// Atomic credential replacement invalidates it even at equal size and mtime.
func (s *Store) CredentialsReady(id string) bool {
	path := s.AuthPath(id)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	s.healthMu.Lock()
	cached, ok := s.health[id]
	s.healthMu.Unlock()
	if ok && os.SameFile(info, cached.info) && info.ModTime().Equal(cached.info.ModTime()) && info.Size() == cached.info.Size() && info.Mode() == cached.info.Mode() {
		return cached.usable
	}
	cookies, err := LoadCookiesFromAuthFile(path)
	if err != nil {
		return false
	}
	usable := len(cookies) > 0
	s.healthMu.Lock()
	s.health[id] = credentialHealth{info, usable}
	s.healthMu.Unlock()
	return usable
}

// LoadCredentials returns matching metadata and cookies for a network operation.
func (s *Store) LoadCredentials(id string) (Meta, map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	meta := s.accounts[id]
	if meta == nil {
		return Meta{}, nil, ErrAccountNotFound
	}
	cookies, err := s.loadCookiesLocked(id)
	return cloneMeta(meta), cookies, err
}

func (s *Store) matchProbeAccountLocked(before Meta, cookies map[string]string) (*Meta, error) {
	current := s.accounts[before.ID]
	if current == nil {
		return nil, ErrAccountNotFound
	}
	if current.AuthUser != before.AuthUser || current.CreatedAt != before.CreatedAt {
		return nil, ErrAccountProbeStale
	}
	loaded, err := s.loadCookiesLocked(before.ID)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(cookies, loaded) {
		return nil, ErrCookiesChanged
	}
	return current, nil
}

// CommitAccountProbe merges an email or tier probe into the current account
// after checking that its identity and credentials still match the probe.
func (s *Store) CommitAccountProbe(before Meta, cookies map[string]string, email, tier string, checkedAt *float64) (Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.matchProbeAccountLocked(before, cookies)
	if err != nil {
		return Meta{}, err
	}
	if tier != "" && ((current.Tier != before.Tier && current.Tier != tier) ||
		(checkedAt != nil && current.TierCheckedAt != nil && *current.TierCheckedAt > *checkedAt)) {
		return Meta{}, ErrAccountProbeStale
	}
	if email != "" && current.Email != nil && *current.Email != email && (before.Email == nil || *current.Email != *before.Email) {
		return Meta{}, ErrAccountProbeStale
	}
	next := cloneMeta(current)
	if email != "" {
		next.Email = &email
	}
	if tier != "" {
		next.Tier = tier
		if checkedAt != nil {
			next.TierCheckedAt = cloneFloatPtr(checkedAt)
		}
	}
	if err := s.saveMetaLocked(next, current); err != nil {
		return Meta{}, err
	}
	return cloneMeta(s.accounts[before.ID]), nil
}

// createProbedSubAccount refuses discoveries from credentials since replaced
// or removed and copies the parent's current scheduling options.
func (s *Store) createProbedSubAccount(before Meta, cookies map[string]string, sub Meta) error {
	if !IsValidAccountID(sub.ID) {
		return fmt.Errorf("invalid account id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.matchProbeAccountLocked(before, cookies)
	if err != nil {
		return err
	}
	sub.Group = current.Group
	sub.ProxyURL = cloneStringPtr(current.ProxyURL)
	return s.createLocked(sub, cookies)
}

// UpdateAccountCookies rotates cookies for an account and its siblings.
func (s *Store) UpdateAccountCookies(id string, newCookies map[string]string, overwriteKeys map[string]bool, rotatedAt *float64) error {
	if !IsValidAccountID(id) {
		return fmt.Errorf("invalid account id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.updateAccountCookiesLocked(id, newCookies, overwriteKeys, rotatedAt, SessionAnchor(newCookies), nil)
	return err
}

// CommitCookieRotation checks the cookies used by the probe before saving its
// reply, so an older probe cannot replace newly imported or rotated values.
func (s *Store) CommitCookieRotation(id string, before, updated map[string]string) ([]string, error) {
	changed, _, err := s.CommitCookieRotationDetailed(id, before, updated)
	return changed, err
}

// CommitCookieRotationDetailed also returns the IDs of updated credential files.
func (s *Store) CommitCookieRotationDetailed(id string, before, updated map[string]string) (changed []string, affectedIDs []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := s.accounts[id]
	if meta == nil {
		return nil, nil, ErrAccountNotFound
	}
	current, err := s.loadCookiesLocked(id)
	if err != nil {
		return nil, nil, err
	}
	if !maps.Equal(before, current) {
		return nil, nil, ErrCookiesChanged
	}
	overwrite := map[string]bool{}
	changed = []string{}
	for k, v := range updated {
		if current[k] != v {
			overwrite[k] = true
			changed = append(changed, k)
		}
	}
	now := float64(time.Now().Unix())
	if len(changed) == 0 {
		edited := cloneMeta(meta)
		ts := now
		edited.LastRotatedAt = &ts
		return changed, nil, s.saveMetaLocked(edited, meta)
	}
	sort.Strings(changed)
	affected, err := s.updateAccountCookiesLocked(id, updated, overwrite, &now, SessionAnchor(current), nil)
	if err != nil {
		return nil, nil, err
	}
	return changed, affected, nil
}

// CurrentCookieChanges accepts a response only for fields still at the
// version sent with the request. Independently rotated fields are preserved.
func CurrentCookieChanges(current, before, updated map[string]string) map[string]string {
	if SessionAnchor(current) != SessionAnchor(before) {
		return nil
	}
	changes := map[string]string{}
	for key, value := range updated {
		if transport.RotateCookieWhitelist[key] && value != "" && current[key] == before[key] && current[key] != value {
			changes[key] = value
		}
	}
	return changes
}

// PersistSetCookies merges upstream Set-Cookie updates into the matching account
// (and shared cookie siblings) by overwriting only changed rotating keys.
func (s *Store) PersistSetCookies(authFile string, before, updated map[string]string) ([]string, error) {
	if s == nil || len(updated) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	targetID := ""
	if clean := strings.TrimSpace(authFile); clean != "" {
		clean = filepath.Clean(clean)
		for _, id := range s.order {
			if filepath.Clean(s.AuthPath(id)) == clean {
				targetID = id
				break
			}
		}
	}
	if targetID == "" {
		if anchor := SessionAnchor(before); anchor != "" {
			for _, id := range s.order {
				if otherAnchor(s, id) == anchor {
					targetID = id
					break
				}
			}
		}
	}
	if targetID == "" {
		return nil, ErrAccountNotFound
	}
	current, err := s.loadCookiesLocked(targetID)
	if err != nil {
		return nil, err
	}
	updated = CurrentCookieChanges(current, before, updated)
	overwrite := map[string]bool{}
	changed := []string{}
	for k := range updated {
		overwrite[k] = true
		changed = append(changed, k)
	}
	if len(changed) == 0 {
		return nil, nil
	}
	sort.Strings(changed)
	if _, err := s.updateAccountCookiesLocked(targetID, updated, overwrite, nil, SessionAnchor(current), before); err != nil {
		return nil, err
	}
	return changed, nil
}

func (s *Store) updateAccountCookiesLocked(id string, newCookies map[string]string, overwriteKeys map[string]bool, rotatedAt *float64, anchor string, before map[string]string) ([]string, error) {
	meta, ok := s.accounts[id]
	if !ok {
		return nil, ErrAccountNotFound
	}
	targets := []string{id}
	for _, otherID := range s.order {
		if otherID == id {
			continue
		}
		other := s.accounts[otherID]
		if other == nil {
			continue
		}
		if (meta.CookieID != nil && *meta.CookieID != "" && other.CookieID != nil && *meta.CookieID == *other.CookieID) ||
			(anchor != "" && otherAnchor(s, otherID) == anchor) {
			targets = append(targets, otherID)
		}
	}
	previousCookies := make(map[string]map[string]string, len(targets))
	previousMeta := make(map[string]*Meta, len(targets))
	updatedIDs := make([]string, 0, len(targets))
	write := func(target string) error {
		var original map[string]string
		if rotatedAt != nil || overwriteKeys != nil {
			var err error
			original, err = s.loadCookiesLocked(target)
			if err != nil {
				return err
			}
		}
		merged := map[string]string{}
		if overwriteKeys != nil {
			merged = maps.Clone(original)
		}
		changes := newCookies
		if before != nil && target != id {
			changes = CurrentCookieChanges(original, before, newCookies)
			if len(changes) == 0 {
				return nil
			}
		}
		for k, v := range changes {
			if overwriteKeys == nil || overwriteKeys[k] {
				merged[k] = v
			}
		}
		if err := s.saveAuth(target, merged); err != nil {
			return err
		}
		if rotatedAt == nil {
			return nil
		}
		prior := s.accounts[target]
		next := cloneMeta(prior)
		next.LastRotatedAt = cloneFloatPtr(rotatedAt)
		if err := s.writeMeta(&next); err != nil {
			return errors.Join(err, s.saveAuth(target, original))
		}
		previousCookies[target], previousMeta[target] = original, prior
		s.accounts[target] = &next
		return nil
	}
	for _, target := range targets {
		if err := write(target); err != nil {
			if target == id {
				return nil, err
			}
			logging.Warning("accounts", "同步兄弟账号 %s 的 Cookie 失败，已跳过: %v", target, err)
			continue
		}
		updatedIDs = append(updatedIDs, target)
	}
	if rotatedAt == nil {
		return updatedIDs, nil
	}
	if err := s.saveRegistryLocked(); err != nil {
		for _, target := range updatedIDs {
			prior := previousMeta[target]
			s.accounts[target] = prior
			err = errors.Join(err, s.saveAuth(target, previousCookies[target]), s.writeMeta(prior))
		}
		return nil, err
	}
	return updatedIDs, nil
}

func otherAnchor(s *Store, id string) string {
	cookies, err := s.loadCookiesLocked(id)
	if err != nil {
		return ""
	}
	return SessionAnchor(cookies)
}

// SessionAnchor computes the stable credential anchor.
func SessionAnchor(cookies map[string]string) string {
	for _, key := range []string{"SAPISID", "__Secure-3PAPISID", "__Secure-1PAPISID", "SID", "__Secure-3PSID"} {
		if v := strings.TrimSpace(cookies[key]); v != "" {
			return v
		}
	}
	return ""
}

// SetGroup checks the reviewed target before even a no-op. Legacy PUT
// supplies only an optional original group, not a revision.
func (s *Store) SetGroup(id, group string, expected *string, revision string) (Meta, error) {
	meta, _, err := s.EditIfChanged(id, func(m *Meta) (bool, error) {
		if revision != "" && m.groupRevision != revision || expected != nil && m.Group != *expected {
			return false, ErrGroupChanged
		}
		if m.Group == group {
			return false, nil
		}
		m.Group = group
		return true, nil
	})
	return meta, err
}

// Groups returns the distinct account groups.
func (s *Store) Groups() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	set := map[string]bool{}
	for _, m := range s.accounts {
		if m.Group != "" {
			set[m.Group] = true
		}
	}
	out := make([]string, 0, len(set))
	for g := range set {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// setEnabledLocked writes changed metadata in registry order. If any file
// fails, restore both the in-memory snapshot and previously written files.
func (s *Store) setEnabledLocked(desired map[string]bool) error {
	previous := make(map[string]*Meta)
	active := s.activeID
	rollback := func(err error) error {
		s.activeID = active
		for id, old := range previous {
			s.accounts[id] = old
			err = errors.Join(err, s.writeMeta(old))
		}
		return err
	}
	for _, id := range s.order {
		enabled, ok := desired[id]
		m := s.accounts[id]
		if !ok || m == nil || m.Enabled == enabled {
			continue
		}
		next := *m
		next.Enabled = enabled
		next.deleteRevision = s.nextProfileRevision()
		if err := s.writeMeta(&next); err != nil {
			return rollback(err)
		}
		previous[id] = m
		s.accounts[id] = &next
	}
	if m := s.accounts[active]; m != nil && !m.Enabled {
		s.activeID = ""
	}
	if len(previous) == 0 && active == s.activeID {
		return nil
	}
	if err := s.saveRegistryLocked(); err != nil {
		return rollback(err)
	}
	return nil
}

// ToggleGroup enables or disables all accounts in a group.
func (s *Store) ToggleGroup(group string, enabled bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	desired := map[string]bool{}
	for id, m := range s.accounts {
		if m != nil && m.Group == group {
			desired[id] = enabled
		}
	}
	if err := s.setEnabledLocked(desired); err != nil {
		return 0, err
	}
	return len(desired), nil
}

// Presets returns deep copies of all presets.
func (s *Store) Presets() []Preset {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Preset, 0, len(s.presets))
	for _, id := range s.presetOrder {
		if p, ok := s.presets[id]; ok {
			out = append(out, clonePreset(p))
		}
	}
	return out
}

// GetPreset returns a deep copy of one preset.
func (s *Store) GetPreset(id string) (Preset, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.presets[id]
	if !ok {
		return Preset{}, false
	}
	return clonePreset(p), true
}

// CreateOrUpdatePreset stores a preset and returns the saved copy with generated fields.
func (s *Store) CreateOrUpdatePreset(p Preset) (Preset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.savePresetLocked(p)
}

// CreateSnapshotPreset stores the current enabled IDs. A non-nil expected
// list (including an empty list) must match before anything is written.
func (s *Store) CreateSnapshotPreset(name, description string, expected []string) (Preset, error) {
	return s.createSnapshotPreset(name, description, expected, "")
}

// CreateSnapshotPresetOnce uses the preset itself as a durable receipt. The
// dedicated ID space cannot overlap with the legacy 8-hex-digit generator.
// Deleting the preset also retires the receipt.
func (s *Store) CreateSnapshotPresetOnce(name, description string, expected []string, requestID string) (Preset, error) {
	if !hex128Pattern.MatchString(requestID) {
		return Preset{}, ErrSnapshotInvalidKey
	}
	if expected == nil {
		return Preset{}, ErrSnapshotInvalidIDs
	}
	return s.createSnapshotPreset(cmp.Or(name, unnamedPreset), description, expected, "preset_"+requestID)
}

func (s *Store) createSnapshotPreset(name, description string, expected []string, presetID string) (Preset, error) {
	ids := slices.Clone(expected)
	checked := ids != nil
	if checked {
		slices.Sort(ids)
		for i, id := range ids {
			if !IsValidAccountID(id) || (i > 0 && ids[i-1] == id) {
				return Preset{}, ErrSnapshotInvalidIDs
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// A replay acknowledges the original write, not today's enabled set.
	// Never feed a duplicate key into the update path, even with new input.
	if saved := s.presets[presetID]; presetID != "" && saved != nil {
		if saved.IsSystem || saved.Action != "snapshot" || saved.Name != name || saved.Description != description ||
			len(saved.TargetGroups)+len(saved.TargetTiers) != 0 || !slices.Equal(saved.AccountIDs, ids) {
			return Preset{}, ErrSnapshotKeyConflict
		}
		return clonePreset(saved), nil
	}
	// Registry order is sorted. Compare the enabled subsequence without
	// cloning account metadata, then keep the lock through preset persistence.
	matched := 0
	for _, id := range s.order {
		if m := s.accounts[id]; m == nil || !m.Enabled {
			continue
		}
		if !checked {
			ids = append(ids, id)
		} else if matched == len(ids) || ids[matched] != id {
			return Preset{}, ErrSnapshotConflict
		} else {
			matched++
		}
	}
	if checked && matched != len(ids) {
		return Preset{}, ErrSnapshotConflict
	}
	return s.savePresetLocked(Preset{ID: presetID, Name: name, Description: description, Action: "snapshot", AccountIDs: ids})
}

func (s *Store) savePresetLocked(p Preset) (Preset, error) {
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	if p.ID == "" {
		p.ID = fmt.Sprintf("preset_%s", randomHex(8))
	}
	if !IsValidAccountID(p.ID) {
		return Preset{}, fmt.Errorf("invalid preset id")
	}
	p.Name = cmp.Or(p.Name, unnamedPreset)
	if p.Action == "" {
		p.Action = "snapshot"
	}
	if p.AccountIDs == nil {
		p.AccountIDs = []string{}
	}
	if p.TargetTiers == nil {
		p.TargetTiers = []string{}
	}
	if p.TargetGroups == nil {
		p.TargetGroups = []string{}
	}
	prevPreset, hadPrev := s.presets[p.ID]
	if hadPrev && p.CreatedAt == "" {
		p.CreatedAt = prevPreset.CreatedAt
	}
	if p.CreatedAt == "" {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	cp := clonePreset(&p)
	cp.deleteRevision = s.nextProfileRevision()
	s.presets[p.ID] = &cp
	if err := s.savePresetsLocked(); err != nil {
		if hadPrev {
			s.presets[p.ID] = prevPreset
		} else {
			delete(s.presets, p.ID)
		}
		return Preset{}, err
	}
	// Only the map is persisted. Update the sorted index after commit so
	// we don't copy the entire slice for rollback or sort it on each save.
	if !hadPrev {
		i, _ := slices.BinarySearch(s.presetOrder, p.ID)
		s.presetOrder = slices.Insert(s.presetOrder, i, p.ID)
	}
	return clonePreset(&cp), nil
}

// SavePreset stores a preset.
func (s *Store) SavePreset(p Preset) error {
	_, err := s.CreateOrUpdatePreset(p)
	return err
}

// DeletePreset removes a non-system preset.
func (s *Store) DeletePreset(id string) error {
	return s.deletePreset(id, "")
}

// DeletePresetChecked holds the same lock through comparison and persistence.
func (s *Store) DeletePresetChecked(id, revision string) error {
	if !hex128Pattern.MatchString(revision) {
		return ErrDeleteInvalidRevision
	}
	return s.deletePreset(id, revision)
}

func (s *Store) deletePreset(id, revision string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.presets[id]
	if !ok {
		return ErrPresetNotFound
	}
	if existing.IsSystem {
		return ErrPresetSystem
	}
	if revision != "" && existing.deleteRevision != revision {
		return ErrPresetDeleteConflict
	}
	delete(s.presets, id)
	if err := s.savePresetsLocked(); err != nil {
		s.presets[id] = existing
		return err
	}
	if i, found := slices.BinarySearch(s.presetOrder, id); found {
		s.presetOrder = slices.Delete(s.presetOrder, i, i+1)
	}
	return nil
}

func randomHex(n int) string {
	if n <= 0 {
		return ""
	}
	byteLen := (n + 1) / 2
	b := make([]byte, byteLen)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())[:min(n, 16)]
	}
	return hex.EncodeToString(b)[:n]
}
