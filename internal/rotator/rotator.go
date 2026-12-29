// Package rotator implements sticky account scheduling and quota cooldowns.
package rotator

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/logging"
)

// DripExitSuccesses is the number of consecutive clean successes (started after
// the last observed 429) required before automatically exiting DripMode.
const DripExitSuccesses = 3

// ModelDailyStats holds per-model per-day statistics.
type ModelDailyStats struct {
	Requests                int      `json:"requests"`
	Success                 int      `json:"success"`
	RateLimited             int      `json:"rate_limited"`
	RateLimitedTotal        int      `json:"rate_limited_total"`
	Errors                  int      `json:"errors"`
	PromptTokens            int      `json:"prompt_tokens"`
	CompletionTokens        int      `json:"completion_tokens"`
	ReasoningTokens         int      `json:"reasoning_tokens"`
	CachedTokens            int      `json:"cached_tokens"`
	TotalTokens             int      `json:"total_tokens"`
	LastUsed                *string  `json:"last_used"`
	CooldownUntil           float64  `json:"cooldown_until"`
	DripMode                bool     `json:"drip_mode"`
	ConsecutiveCleanSuccess int      `json:"consecutive_clean_success,omitempty"`
	LastLimitMetric         string   `json:"last_limit_metric,omitempty"`
	LastLimitValue          *int     `json:"last_limit_value,omitempty"`
	LastLimitUnit           string   `json:"last_limit_unit,omitempty"`
	LastLimitDimension      string   `json:"last_limit_dimension,omitempty"`
	LastLimitReason         string   `json:"last_limit_reason,omitempty"`
	LastLimitRetryAfter     *float64 `json:"last_limit_retry_after,omitempty"`
	LimitBadge              string   `json:"limit_badge,omitempty"`

	lastRateLimitObserved time.Time
}

// UnsupportedModelEntry records a temporary per-account per-model isolation window.
type UnsupportedModelEntry struct {
	Until      float64 `json:"until"`
	Reason     string  `json:"reason,omitempty"`
	RecordedAt string  `json:"recorded_at,omitempty"`
}

// Stats is the persisted per-account scheduling state.
type Stats struct {
	AccountID           string                           `json:"account_id"`
	TotalRequests       int                              `json:"total_requests"`
	TotalSuccess        int                              `json:"total_success"`
	TotalRateLimited    int                              `json:"total_rate_limited"`
	TotalErrors         int                              `json:"total_errors"`
	AuthErrors          int                              `json:"auth_errors"`
	LastUsed            *string                          `json:"last_used"`
	LastRateLimited     *string                          `json:"last_rate_limited"`
	LastAuthError       *string                          `json:"last_auth_error"`
	SessionExpired      bool                             `json:"session_expired"`
	LastSessionExpired  *string                          `json:"last_session_expired"`
	SessionExpiredUntil float64                          `json:"session_expired_until,omitempty"`
	SessionExpiredCount int                              `json:"session_expired_count,omitempty"`
	NetworkFaults       int                              `json:"network_faults,omitempty"`
	LastNetworkFault    *string                          `json:"last_network_fault,omitempty"`
	NetworkAvoidUntil   float64                          `json:"network_avoid_until,omitempty"`
	UnsupportedModels   map[string]UnsupportedModelEntry `json:"unsupported_models,omitempty"`
	DailyDateLA         string                           `json:"daily_date_la"`
	DailyModels         map[string]*ModelDailyStats      `json:"daily_models"`

	// In-flight successes may only clear failures observed before their start.
	lastAuthErrorObserved      time.Time
	lastSessionExpiredObserved time.Time
	lastNetworkFaultObserved   time.Time
}

// Config is the rotator configuration.
type Config struct {
	MaxRetries          int                `json:"max_retries"`
	Strategy            string             `json:"strategy"`
	StickinessBonus     float64            `json:"stickiness_bonus"`
	StickinessThreshold float64            `json:"stickiness_threshold"`
	DripPenalty         float64            `json:"drip_penalty"`
	TierWeights         map[string]float64 `json:"tier_weights"`
	Cooldowns           struct {
		RateLimitedShort        int `json:"rate_limited_short"`
		RateLimitedDrip         int `json:"rate_limited_drip"`
		RateLimitedDripExtended int `json:"rate_limited_drip_extended"`
	} `json:"cooldowns"`
	tierQuotas map[string]any
}

// Rotator schedules accounts.
type Rotator struct {
	mu              sync.Mutex
	refreshMu       sync.Mutex
	saveMu          sync.Mutex
	store           *accounts.Store
	statePath       string
	persist         bool
	cfg             Config
	cfgRev          string
	stats           map[string]*Stats
	stateGen        uint64
	savedGen        uint64
	quotaSiblingsFn func(string) []string
	isPaidModelFn   func(string) bool
}

// SetQuotaSiblingsProvider registers a lookup returning model IDs sharing an upstream quota bucket.
// Reports may call this lookup concurrently with scheduler operations.
func (r *Rotator) SetQuotaSiblingsProvider(fn func(string) []string) {
	r.mu.Lock()
	r.quotaSiblingsFn = fn
	r.mu.Unlock()
}

// SetPaidModelProvider registers a lookup indicating whether a model requires a paid tier
// so Pro_Trial accounts can be softly deprioritized behind paid Pro/Ultra accounts.
func (r *Rotator) SetPaidModelProvider(fn func(string) bool) {
	r.mu.Lock()
	r.isPaidModelFn = fn
	r.mu.Unlock()
}

var (
	pacificLocOnce sync.Once
	pacificLoc     *time.Location
)

// New creates a rotator bound to an account store.
func New(store *accounts.Store, statePath string, persist bool) *Rotator {
	r := &Rotator{store: store, statePath: statePath, persist: persist, stats: map[string]*Stats{}}
	snapshot := config.Read()
	r.cfg = loadConfig(snapshot.Document)
	r.cfgRev = snapshot.Revision
	if persist {
		r.load()
	}
	return r
}

// refreshConfig loads updated rotator config outside r.mu to avoid lock contention.
func (r *Rotator) refreshConfig() {
	snapshot := config.Read()
	r.mu.Lock()
	unchanged := snapshot.Revision == r.cfgRev
	r.mu.Unlock()
	if unchanged {
		return
	}
	// An older reader must not overwrite a revision another refresh just
	// published. Re-read only on the rare serialized refresh path.
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	snapshot = config.Read()
	cfg := loadConfig(snapshot.Document)
	r.mu.Lock()
	r.cfg = cfg
	r.cfgRev = snapshot.Revision
	r.mu.Unlock()
}

func loadConfig(doc map[string]any) Config {
	c := Config{
		MaxRetries: 5, Strategy: "sticky", StickinessBonus: 2000, StickinessThreshold: 0.8,
		DripPenalty: 500, TierWeights: map[string]float64{"free": 0, "plus": 0.5, "pro_trial": 0.75, "pro": 1, "ultra": 2, "ultra_20x": 3},
	}
	c.Cooldowns.RateLimitedShort = 60
	c.Cooldowns.RateLimitedDrip = 300
	c.Cooldowns.RateLimitedDripExtended = 600
	c.tierQuotas, _ = doc["tier_quotas"].(map[string]any)
	raw, ok := doc["rotator"].(map[string]any)
	if !ok {
		return c
	}
	if n, ok := asInt(raw["max_retries"]); ok {
		c.MaxRetries = clamp(n, 1, 20)
	}
	if s, ok := raw["strategy"].(string); ok {
		c.Strategy = strategyName(s)
	}
	if n, ok := asFloat(raw["stickiness_bonus"]); ok {
		c.StickinessBonus = n
	}
	if n, ok := asFloat(raw["stickiness_threshold"]); ok {
		c.StickinessThreshold = n
	}
	if n, ok := asFloat(raw["drip_penalty"]); ok {
		c.DripPenalty = n
	}
	if m, ok := raw["tier_weights"].(map[string]any); ok {
		for k, v := range m {
			if n, ok := asFloat(v); ok {
				c.TierWeights[strings.ToLower(strings.TrimSpace(k))] = n
			}
		}
	}
	if m, ok := raw["cooldowns"].(map[string]any); ok {
		if n, ok := asInt(m["rate_limited_short"]); ok {
			c.Cooldowns.RateLimitedShort = n
		}
		if n, ok := asInt(m["rate_limited_drip"]); ok {
			c.Cooldowns.RateLimitedDrip = n
		}
		if n, ok := asInt(m["rate_limited_drip_extended"]); ok {
			c.Cooldowns.RateLimitedDripExtended = n
		}
	}
	return c
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f, true
		}
	}
	return 0, false
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// MaxRetries returns the configured retry budget.
func (r *Rotator) MaxRetries() int {
	r.refreshConfig()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg.MaxRetries
}

// Strategy returns the active rotation strategy name.
func (r *Rotator) Strategy() string {
	r.refreshConfig()
	r.mu.Lock()
	defer r.mu.Unlock()
	return strategyName(r.cfg.Strategy)
}

func strategyName(strategy string) string {
	strategy = strings.TrimSpace(strategy)
	if strategy == "" {
		return "sticky"
	}
	return strategy
}

func (r *Rotator) load() {
	b, err := os.ReadFile(r.statePath)
	if err != nil {
		return
	}
	var doc map[string]*Stats
	if err := json.Unmarshal(b, &doc); err != nil {
		return
	}
	if doc == nil {
		return
	}
	sanitized := make(map[string]*Stats, len(doc))
	for id, s := range doc {
		if s == nil {
			continue
		}
		if s.AccountID == "" {
			s.AccountID = id
		}
		if s.DailyModels == nil {
			s.DailyModels = map[string]*ModelDailyStats{}
		} else {
			for mk, dm := range s.DailyModels {
				if dm == nil {
					delete(s.DailyModels, mk)
				}
			}
		}
		sanitized[id] = s
	}
	r.stats = sanitized
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (r *Rotator) snapshotLocked() map[string]*Stats {
	snap := make(map[string]*Stats, len(r.stats))
	for id, s := range r.stats {
		if s == nil {
			continue
		}
		snap[id] = cloneStats(s)
	}
	return snap
}

func cloneStats(s *Stats) *Stats {
	cp := *s
	// Both persistence and report generation iterate this map after unlocking.
	cp.UnsupportedModels = maps.Clone(s.UnsupportedModels)
	cp.LastUsed = cloneStringPtr(s.LastUsed)
	cp.LastRateLimited = cloneStringPtr(s.LastRateLimited)
	cp.LastAuthError = cloneStringPtr(s.LastAuthError)
	cp.LastSessionExpired = cloneStringPtr(s.LastSessionExpired)
	cp.LastNetworkFault = cloneStringPtr(s.LastNetworkFault)
	cp.DailyModels = make(map[string]*ModelDailyStats, len(s.DailyModels))
	// The snapshot owns all daily counters for the same lifetime. Allocate
	// them together while holding the scheduling lock.
	daily := make([]ModelDailyStats, 0, len(s.DailyModels))
	for mk, dm := range s.DailyModels {
		if dm == nil {
			continue
		}
		daily = append(daily, *dm)
		row := &daily[len(daily)-1]
		row.LastUsed = cloneStringPtr(dm.LastUsed)
		if dm.LastLimitValue != nil {
			v := *dm.LastLimitValue
			row.LastLimitValue = &v
		}
		if dm.LastLimitRetryAfter != nil {
			v := *dm.LastLimitRetryAfter
			row.LastLimitRetryAfter = &v
		}
		cp.DailyModels[mk] = row
	}
	return &cp
}

func (r *Rotator) flushState() {
	if err := r.SaveState(); err != nil {
		logging.Warning("rotator", "saving scheduler state: %v", err)
	}
}

// SaveState persists dirty state snapshots in capture order.
func (r *Rotator) SaveState() error {
	if !r.persist {
		return nil
	}
	r.saveMu.Lock()
	defer r.saveMu.Unlock()
	r.mu.Lock()
	gen := r.stateGen
	if gen == r.savedGen {
		r.mu.Unlock()
		return nil
	}
	snap := r.snapshotLocked()
	r.mu.Unlock()
	if err := accounts.AtomicWriteJSON(r.statePath, snap, true); err != nil {
		return err
	}
	r.mu.Lock()
	if gen > r.savedGen {
		r.savedGen = gen
	}
	r.mu.Unlock()
	return nil
}

func (r *Rotator) ensure(accountID string) *Stats {
	if s, ok := r.stats[accountID]; ok && s != nil {
		if s.DailyModels == nil {
			s.DailyModels = map[string]*ModelDailyStats{}
		}
		return s
	}
	s := &Stats{AccountID: accountID, DailyModels: map[string]*ModelDailyStats{}}
	r.stats[accountID] = s
	return s
}

func pacificLocation() *time.Location {
	pacificLocOnce.Do(func() {
		if loc, err := time.LoadLocation("America/Los_Angeles"); err == nil {
			pacificLoc = loc
		} else {
			pacificLoc = time.FixedZone("PST", -8*3600)
		}
	})
	return pacificLoc
}

func pacificDateKey(t time.Time) string {
	return t.In(pacificLocation()).Format("2006-01-02")
}

func secondsUntilPacificMidnight(now time.Time) int {
	return max(1, int(math.Ceil(NextResetTime(now).Sub(now).Seconds())))
}

// NextResetTime returns the upcoming midnight in America/Los_Angeles.
func NextResetTime(now time.Time) time.Time {
	loc := pacificLocation()
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc)
}

// NextResetISO returns the upcoming Pacific midnight timestamp formatted as RFC3339.
func NextResetISO(now time.Time) string {
	return NextResetTime(now).Format(time.RFC3339)
}

// SecondsUntilReset returns seconds until the upcoming Pacific midnight reset.
func SecondsUntilReset(now time.Time) int {
	return secondsUntilPacificMidnight(now)
}

func nowTimestampUTC() string {
	return time.Now().UTC().Format("2006-01-02 15:04:05")
}

func normalizeModelKey(model string) string {
	m := strings.TrimPrefix(strings.TrimSpace(strings.ToLower(model)), "models/")
	if m == "" {
		return "general"
	}
	return m
}

func (r *Rotator) resetIfStaleDayLocked(s *Stats) {
	resetIfStaleDay(s, pacificDateKey(time.Now()))
}

func resetIfStaleDay(s *Stats, today string) {
	if s.DailyDateLA == today {
		return
	}
	now := float64(time.Now().Unix())
	preserved := map[string]*ModelDailyStats{}
	for k, d := range s.DailyModels {
		if d != nil && d.LastLimitRetryAfter != nil && *d.LastLimitRetryAfter > 0 && d.CooldownUntil > now {
			retry := *d.LastLimitRetryAfter
			var valCopy *int
			if d.LastLimitValue != nil {
				v := *d.LastLimitValue
				valCopy = &v
			}
			preserved[k] = &ModelDailyStats{
				lastRateLimitObserved: d.lastRateLimitObserved,
				CooldownUntil:         d.CooldownUntil,
				DripMode:              d.DripMode,
				LastLimitMetric:       d.LastLimitMetric,
				LastLimitValue:        valCopy,
				LastLimitUnit:         d.LastLimitUnit,
				LastLimitDimension:    d.LastLimitDimension,
				LastLimitReason:       d.LastLimitReason,
				LastLimitRetryAfter:   &retry,
				LimitBadge:            d.LimitBadge,
			}
		}
	}
	s.DailyDateLA = today
	s.DailyModels = preserved
}

func (r *Rotator) daily(accountID, model string) *ModelDailyStats {
	s := r.ensure(accountID)
	r.resetIfStaleDayLocked(s)
	key := normalizeModelKey(model)
	if d, ok := s.DailyModels[key]; ok && d != nil {
		return d
	}
	d := &ModelDailyStats{}
	s.DailyModels[key] = d
	return d
}

func lookupMapCaseInsensitive(m map[string]any, key string) (any, bool) {
	if m == nil {
		return nil, false
	}
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

// TierQuotaLimits holds the daily request and optional daily token soft quotas.
type TierQuotaLimits struct {
	DailyLimit      int
	DailyTokenLimit int
}

// ResolveTierQuota returns the daily request quota for a tier/model.
func ResolveTierQuota(tier, model string) int {
	return ResolveTierQuotaLimits(tier, model).DailyLimit
}

// ResolveTierQuotaLimits returns the daily request and optional token quotas for a tier/model.
func ResolveTierQuotaLimits(tier, model string) TierQuotaLimits {
	raw, _ := config.Get()["tier_quotas"].(map[string]any)
	return resolveTierQuotaLimits(raw, tier, model)
}

func resolveTierQuota(raw map[string]any, tier, model string) int {
	return resolveTierQuotaLimits(raw, tier, model).DailyLimit
}

func resolveTierQuotaLimits(raw map[string]any, tier, model string) TierQuotaLimits {
	if raw == nil {
		return TierQuotaLimits{DailyLimit: 20}
	}
	normModel := normalizeModelKey(model)
	overrideRules, _ := lookupMapCaseInsensitive(raw, "overrides")
	if overrides, ok := overrideRules.(map[string]any); ok {
		if mv, ok := lookupMapCaseInsensitive(overrides, normModel); ok {
			if n, ok := asInt(mv); ok {
				return TierQuotaLimits{DailyLimit: n}
			}
			if m, ok := mv.(map[string]any); ok {
				if v, ok := lookupMapCaseInsensitive(m, tier); ok {
					if n, ok := asInt(v); ok {
						return TierQuotaLimits{DailyLimit: n}
					}
					if tm, ok := v.(map[string]any); ok {
						out := TierQuotaLimits{DailyLimit: 20}
						if n, ok := asInt(tm["daily_limit"]); ok {
							out.DailyLimit = n
						}
						if tlim, ok := asInt(tm["daily_token_limit"]); ok && tlim > 0 {
							out.DailyTokenLimit = tlim
						}
						return out
					}
				}
				out := TierQuotaLimits{DailyLimit: 20}
				hasOverride := false
				if n, ok := asInt(m["default_limit"]); ok {
					out.DailyLimit = n
					hasOverride = true
				}
				if n, ok := asInt(m["daily_limit"]); ok {
					out.DailyLimit = n
					hasOverride = true
				}
				if tlim, ok := asInt(m["default_token_limit"]); ok && tlim > 0 {
					out.DailyTokenLimit = tlim
					hasOverride = true
				}
				if tlim, ok := asInt(m["daily_token_limit"]); ok && tlim > 0 {
					out.DailyTokenLimit = tlim
					hasOverride = true
				}
				if hasOverride {
					return out
				}
			}
		}
	}
	tv, ok := lookupMapCaseInsensitive(raw, tier)
	if !ok {
		return TierQuotaLimits{DailyLimit: 20}
	}
	t, ok := tv.(map[string]any)
	if !ok {
		return TierQuotaLimits{DailyLimit: 20}
	}
	type candidateRule struct {
		key        string
		priority   int
		matchLen   int
		limit      int
		tokenLimit int
	}
	var best candidateRule
	found := false
	for key, val := range t {
		if key == "default_limit" || key == "default_token_limit" {
			continue
		}
		rm, ok := val.(map[string]any)
		if !ok {
			continue
		}
		prio, matchLen, ok := quotaRuleMatchPriority(key, rm["match"], normModel)
		if !ok {
			continue
		}
		if n, ok := asInt(rm["daily_limit"]); ok {
			tlim, _ := asInt(rm["daily_token_limit"])
			if tlim < 0 {
				tlim = 0
			}
			// Prefer the highest priority, then the longest match, then lexical key.
			if !found || prio < best.priority || prio == best.priority &&
				(matchLen > best.matchLen || matchLen == best.matchLen && key < best.key) {
				best = candidateRule{key, prio, matchLen, n, tlim}
				found = true
			}
		}
	}
	if found {
		return TierQuotaLimits{DailyLimit: best.limit, DailyTokenLimit: best.tokenLimit}
	}
	out := TierQuotaLimits{DailyLimit: 20}
	if n, ok := asInt(t["default_limit"]); ok {
		out.DailyLimit = n
	}
	if tlim, ok := asInt(t["default_token_limit"]); ok && tlim > 0 {
		out.DailyTokenLimit = tlim
	}
	return out
}

func quotaExhaustion(d *ModelDailyStats, limits TierQuotaLimits) float64 {
	if d == nil {
		return 0
	}
	reqLimit := limits.DailyLimit
	if reqLimit <= 0 {
		reqLimit = 1
	}
	rate := float64(d.Requests) / float64(reqLimit)
	if limits.DailyTokenLimit > 0 {
		if tokRate := float64(d.TotalTokens) / float64(limits.DailyTokenLimit); tokRate > rate {
			rate = tokRate
		}
	}
	return rate
}

func quotaSiblings(fn func(string) []string, model string) []string {
	norm := normalizeModelKey(model)
	if model == "" || norm == "general" {
		return []string{norm}
	}
	if fn == nil {
		return []string{norm}
	}
	siblings := fn(norm)
	if len(siblings) == 0 {
		return []string{norm}
	}
	seen := make(map[string]bool, len(siblings)+1)
	out := make([]string, 0, len(siblings)+1)
	seen[norm] = true
	out = append(out, norm)
	for _, s := range siblings {
		k := normalizeModelKey(s)
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func (s *Stats) isSessionExpiredActive(now time.Time) bool {
	if s == nil || !s.SessionExpired {
		return false
	}
	cur := float64(now.Unix())
	deadline := s.SessionExpiredUntil
	if deadline <= 0 && s.LastSessionExpired != nil && *s.LastSessionExpired != "" {
		if t, err := time.Parse("2006-01-02 15:04:05", *s.LastSessionExpired); err == nil {
			// Legacy compatibility: treat persisted session_expired without deadline as 30m TTL.
			deadline = float64(t.Add(30 * time.Minute).Unix())
		}
	}
	if deadline > 0 && cur >= deadline {
		return false
	}
	return true
}

func (s *Stats) isModelUnsupportedLocked(model string, now float64) bool {
	if s == nil || model == "" || len(s.UnsupportedModels) == 0 {
		return false
	}
	key := normalizeModelKey(model)
	entry, ok := s.UnsupportedModels[key]
	if !ok {
		return false
	}
	if entry.Until > 0 && now >= entry.Until {
		delete(s.UnsupportedModels, key)
		return false
	}
	return true
}

// RecordModelUnsupported temporarily isolates a single (accountID, model) pair
// without penalizing or blocking other models on the same account.
func (r *Rotator) RecordModelUnsupported(accountID, model, reason string, ttl time.Duration) {
	if accountID == "" || model == "" {
		return
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	key := normalizeModelKey(model)
	now := time.Now()
	r.mu.Lock()
	s := r.ensure(accountID)
	if s.UnsupportedModels == nil {
		s.UnsupportedModels = map[string]UnsupportedModelEntry{}
	}
	s.UnsupportedModels[key] = UnsupportedModelEntry{
		Until:      float64(now.Add(ttl).Unix()),
		Reason:     strings.TrimSpace(reason),
		RecordedAt: now.UTC().Format("2006-01-02 15:04:05"),
	}
	r.stateGen++
	r.mu.Unlock()
	r.flushState()
}

// IsModelUnsupported reports whether (accountID, model) is currently isolated.
func (r *Rotator) IsModelUnsupported(accountID, model string) bool {
	if accountID == "" || model == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stats[accountID]
	return s.isModelUnsupportedLocked(model, float64(time.Now().Unix()))
}

// ClearModelUnsupported clears active isolation entries for one model or all models on an account.
func (r *Rotator) ClearModelUnsupported(accountID, model string) bool {
	r.mu.Lock()
	key := ""
	if model != "" {
		key = normalizeModelKey(model)
	}
	changed := false
	for id, s := range r.stats {
		if s == nil || len(s.UnsupportedModels) == 0 {
			continue
		}
		if accountID != "" && id != accountID {
			continue
		}
		if key == "" {
			s.UnsupportedModels = nil
			changed = true
		} else if _, ok := s.UnsupportedModels[key]; ok {
			delete(s.UnsupportedModels, key)
			if len(s.UnsupportedModels) == 0 {
				s.UnsupportedModels = nil
			}
			changed = true
		}
	}
	if changed {
		r.stateGen++
	}
	r.mu.Unlock()
	if changed {
		r.flushState()
	}
	return changed
}

// A family becomes usable when the last shared cooldown expires.
func (s *Stats) familyCooldown(group []string) (until float64, source string) {
	for _, key := range group {
		if d := s.DailyModels[key]; d != nil && d.CooldownUntil > until {
			until, source = d.CooldownUntil, key
		}
	}
	return until, source
}

func (r *Rotator) isAvailable(accountID, model string) bool {
	r.mu.Lock()
	lookup := r.quotaSiblingsFn
	r.mu.Unlock()
	group := quotaSiblings(lookup, model)
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.ensure(accountID)
	now := time.Now()
	resetIfStaleDay(s, pacificDateKey(now))
	until, _ := s.familyCooldown(group)
	return !s.isSessionExpiredActive(now) && !s.isModelUnsupportedLocked(model, float64(now.Unix())) && until <= float64(now.Unix())
}

// IsAccountAvailable reports whether an account is enabled, not requiring
// verification, non-expired, and not in cooldown for the given model.
func (r *Rotator) IsAccountAvailable(accountID, model string) bool {
	if r.store != nil {
		if m, ok := r.store.Get(accountID); !ok || !m.Enabled || m.VerificationRequired {
			return false
		}
	}
	return r.isAvailable(accountID, model)
}

// IsSessionExpired reports whether the account is currently within its session-expired isolation window.
func (r *Rotator) IsSessionExpired(accountID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.stats[accountID]
	return state != nil && state.isSessionExpiredActive(time.Now())
}

// SelectionDecision explains why the scheduler kept or switched accounts.
type SelectionDecision struct {
	SwitchReason   string  `json:"switch_reason"`
	ReasonDetail   string  `json:"reason_detail,omitempty"`
	PrevID         string  `json:"prev_id,omitempty"`
	NextID         string  `json:"next_id,omitempty"`
	PrevScore      float64 `json:"prev_score,omitempty"`
	NextScore      float64 `json:"next_score,omitempty"`
	PrevExhaustion float64 `json:"prev_exhaustion,omitempty"`
	PrevRequests   int     `json:"prev_requests,omitempty"`
	PrevQuota      int     `json:"prev_quota,omitempty"`
	PrevTokens     int     `json:"prev_tokens,omitempty"`
	PrevTokenLimit int     `json:"prev_token_limit,omitempty"`
	StickyBonus    float64 `json:"sticky_bonus,omitempty"`
}

// GetNextAccount selects the best account for a model.
func (r *Rotator) GetNextAccount(model, currentID, failedID string, requiredTiers []string, activeGroups []string, sessionExpired bool) *accounts.Meta {
	next, _ := r.getNextAccount(model, currentID, failedID, requiredTiers, activeGroups, sessionExpired, nil)
	return next
}

// NextAvailable excludes failed credential loads for the duration of one selection.
func (r *Rotator) NextAvailable(model, currentID string, requiredTiers []string, excluded map[string]bool) *accounts.Meta {
	next, _ := r.getNextAccount(model, currentID, "", requiredTiers, nil, true, excluded)
	return next
}

// NextAvailableWithReason selects the best available account and returns the decision reason.
func (r *Rotator) NextAvailableWithReason(model, currentID string, requiredTiers []string, excluded map[string]bool) (*accounts.Meta, SelectionDecision) {
	return r.getNextAccount(model, currentID, "", requiredTiers, nil, true, excluded)
}

func (r *Rotator) unavailableReasonLocked(all []accounts.Meta, model, currentID, failedID string, requiredTiers, activeGroups, group []string, excluded map[string]bool, nowTime time.Time) string {
	var cur *accounts.Meta
	for i := range all {
		if all[i].ID == currentID {
			cur = &all[i]
			break
		}
	}
	if cur == nil {
		return "账号不在池中"
	}
	if excluded[cur.ID] {
		return "已被本次尝试排除"
	}
	if cur.ID == failedID && failedID != "" {
		return "刚发生失败"
	}
	if !cur.Enabled {
		return "已停用"
	}
	if cur.VerificationRequired {
		return "待验证"
	}
	if len(activeGroups) > 0 && !containsFold(activeGroups, cur.Group) {
		return "分组不匹配"
	}
	if len(requiredTiers) > 0 && !containsFold(requiredTiers, cur.Tier) {
		return fmt.Sprintf("订阅等级 %s 不满足要求", cur.Tier)
	}
	s := r.ensure(cur.ID)
	if s.isSessionExpiredActive(nowTime) {
		return "登录态已失效"
	}
	resetIfStaleDay(s, pacificDateKey(nowTime))
	now := float64(nowTime.Unix())
	if s.isModelUnsupportedLocked(model, now) {
		return "当前模型隔离中"
	}
	if until, key := s.familyCooldown(group); until > now {
		rem := max(1, int(math.Ceil(until-now)))
		if key != group[0] {
			return fmt.Sprintf("共享模型 %s 冷却中(%ds)", key, rem)
		}
		return fmt.Sprintf("429 冷却中(%ds)", rem)
	}
	return "暂不可用"
}

func (r *Rotator) getNextAccount(model, currentID, failedID string, requiredTiers, activeGroups []string, skipFallback bool, excluded map[string]bool) (*accounts.Meta, SelectionDecision) {
	r.refreshConfig()
	all := r.store.List()
	// Lookups may read the catalog or configuration. Resolve each once
	// without holding the scheduling lock across external callbacks.
	r.mu.Lock()
	lookup, paid := r.quotaSiblingsFn, r.isPaidModelFn
	r.mu.Unlock()
	group := quotaSiblings(lookup, model)
	isPaid := paid != nil && paid(model)
	r.mu.Lock()
	defer r.mu.Unlock()
	nowTime := time.Now()
	nowUnix := float64(nowTime.Unix())
	today := pacificDateKey(nowTime)
	decision := SelectionDecision{
		PrevID:      currentID,
		StickyBonus: r.cfg.StickinessBonus,
	}
	candidates := make([]*accounts.Meta, 0, len(all))
	var fallback, failed *accounts.Meta
	var bestCooldown float64
	for i := range all {
		m := &all[i]
		if excluded[m.ID] || !m.Enabled || m.VerificationRequired {
			continue
		}
		if len(activeGroups) > 0 && !containsFold(activeGroups, m.Group) {
			continue
		}
		if len(requiredTiers) > 0 && !containsFold(requiredTiers, m.Tier) {
			continue
		}
		s := r.ensure(m.ID)
		if s.isSessionExpiredActive(nowTime) || s.isModelUnsupportedLocked(model, nowUnix) {
			continue
		}
		resetIfStaleDay(s, today)
		if m.ID == failedID {
			failed = m
			continue
		}
		until, _ := s.familyCooldown(group)
		if until <= nowUnix {
			candidates = append(candidates, m)
		} else if !skipFallback && (fallback == nil || until < bestCooldown) {
			fallback, bestCooldown = m, until
		}
	}
	if len(candidates) == 0 {
		// Only GetNextAccount permits a cooling account. Model isolation
		// and expired sessions remain ineligible even in that mode.
		if !skipFallback {
			if fallback == nil {
				fallback = failed
			}
			if fallback != nil {
				decision.NextID = fallback.ID
				decision.SwitchReason = "cooldown_fallback"
				decision.ReasonDetail = "无健康候选，兜底选用未过期账号"
				return fallback, decision
			}
		}
		decision.SwitchReason = "no_candidate"
		decision.ReasonDetail = "无可用候选账号"
		return nil, decision
	}
	if r.cfg.Strategy == "round_robin" {
		// Store.List is sorted by ID, including when the current account was excluded.
		chosen := candidates[0]
		for i := range candidates {
			if candidates[i].ID > currentID {
				chosen = candidates[i]
				break
			}
		}
		decision.NextID = chosen.ID
		if currentID == "" {
			decision.SwitchReason = "first_select"
			decision.ReasonDetail = "轮询策略首次选号"
		} else if chosen.ID == currentID {
			decision.SwitchReason = "sticky_kept"
			decision.ReasonDetail = "轮询策略仅当前账号可用"
		} else {
			decision.SwitchReason = "round_robin"
			decision.ReasonDetail = "策略设为 round_robin 轮询切号"
		}
		return chosen, decision
	}
	// Scoring must not create a "used today" row on every account.
	limitsByTier := make(map[string]TierQuotaLimits)
	limitsFor := func(tier string) TierQuotaLimits {
		if limits, ok := limitsByTier[tier]; ok {
			return limits
		}
		limits := resolveTierQuotaLimits(r.cfg.tierQuotas, tier, model)
		limitsByTier[tier] = limits
		return limits
	}
	hasUnderThresholdAlt := false
	hasPaidNonTrialAlt := false
	var currentMeta *accounts.Meta
	for _, m := range candidates {
		if m.ID == currentID {
			currentMeta = m
			continue
		}
		if isPaid {
			if strings.EqualFold(strings.TrimSpace(m.Tier), "Pro_Trial") {
				continue
			}
			hasPaidNonTrialAlt = true
		}
		if hasUnderThresholdAlt {
			continue
		}
		altS := r.stats[m.ID]
		altD := altS.usageForScore(group[0])
		if !altD.DripMode && altS.AuthErrors == 0 && altS.NetworkAvoidUntil <= nowUnix &&
			quotaExhaustion(altD, limitsFor(m.Tier)) < r.cfg.StickinessThreshold {
			hasUnderThresholdAlt = true
		}
	}
	var best *accounts.Meta
	var bestScore, curScore float64
	for _, m := range candidates {
		score := r.scoreWithContext(*m, group[0], currentID, limitsFor(m.Tier), isPaid, hasUnderThresholdAlt, hasPaidNonTrialAlt, nowTime)
		if m == currentMeta {
			curScore = score
		}
		if best == nil || score < bestScore {
			best, bestScore = m, score
		}
	}
	decision.NextID = best.ID
	decision.NextScore = math.Round(bestScore*10) / 10
	if currentMeta != nil {
		curS := r.stats[currentMeta.ID]
		curD := curS.usageForScore(group[0])
		curQ := limitsFor(currentMeta.Tier)
		curExhaustion := quotaExhaustion(curD, curQ)
		decision.PrevScore = math.Round(curScore*10) / 10
		decision.PrevExhaustion = math.Round(curExhaustion*1000) / 1000
		decision.PrevRequests = curD.Requests
		decision.PrevQuota = curQ.DailyLimit
		decision.PrevTokens = curD.TotalTokens
		decision.PrevTokenLimit = curQ.DailyTokenLimit
		if best.ID == currentID {
			decision.SwitchReason = "sticky_kept"
			decision.ReasonDetail = fmt.Sprintf("保持粘性(req %d/%d, score %.1f)", curD.Requests, curQ.DailyLimit, decision.PrevScore)
		} else {
			curTrialOnPaid := strings.EqualFold(strings.TrimSpace(currentMeta.Tier), "Pro_Trial") && isPaid
			curNetworkAvoided := curS.NetworkAvoidUntil > nowUnix
			switch {
			case curD.DripMode:
				decision.SwitchReason = "drip_mode"
				decision.ReasonDetail = fmt.Sprintf("当前账号处于滴流模式(需连续 %d 次干净成功退出, 当前 %d/%d)", DripExitSuccesses, curD.ConsecutiveCleanSuccess, DripExitSuccesses)
			case curS.AuthErrors > 0:
				decision.SwitchReason = "auth_error"
				decision.ReasonDetail = fmt.Sprintf("当前账号存在 %d 次认证报错，暂失粘性", curS.AuthErrors)
			case curNetworkAvoided:
				decision.SwitchReason = "network_avoid"
				decision.ReasonDetail = fmt.Sprintf("当前账号处于网络规避期(%ds)", max(1, int(math.Ceil(curS.NetworkAvoidUntil-nowUnix))))
			case curTrialOnPaid && hasPaidNonTrialAlt:
				decision.SwitchReason = "trial_paid_model"
				decision.ReasonDetail = "付费模型优先切至正式 Pro/Ultra 账号（Pro_Trial 降权）"
			case curExhaustion >= r.cfg.StickinessThreshold && hasUnderThresholdAlt:
				decision.SwitchReason = "exhausted_threshold"
				if curQ.DailyTokenLimit > 0 && float64(curD.TotalTokens)/float64(curQ.DailyTokenLimit) >= curExhaustion {
					decision.ReasonDetail = fmt.Sprintf("Token 用量达阈值 %.0f%%（%d/%d，阈值 %.0f%%）", curExhaustion*100, curD.TotalTokens, curQ.DailyTokenLimit, r.cfg.StickinessThreshold*100)
				} else {
					decision.ReasonDetail = fmt.Sprintf("请求配额达阈值 %.0f%%（req %d/%d，阈值 %.0f%%）", curExhaustion*100, curD.Requests, curQ.DailyLimit, r.cfg.StickinessThreshold*100)
				}
			case r.cfg.Strategy == "sticky":
				decision.SwitchReason = "score_beat_sticky"
				decision.ReasonDetail = fmt.Sprintf("候选分 %.1f 低于当前 %.1f（stickiness_bonus=%.0f）", decision.NextScore, decision.PrevScore, r.cfg.StickinessBonus)
			default:
				decision.SwitchReason = "strategy_score"
				decision.ReasonDetail = fmt.Sprintf("策略 %s 选择更低分账号(%.1f < %.1f)", r.cfg.Strategy, decision.NextScore, decision.PrevScore)
			}
		}
	} else if currentID == "" {
		decision.SwitchReason = "first_select"
		decision.ReasonDetail = "首次选取最优账号"
	} else {
		decision.SwitchReason = "current_unavailable"
		decision.ReasonDetail = r.unavailableReasonLocked(all, model, currentID, failedID, requiredTiers, activeGroups, group, excluded, nowTime)
	}
	return best, decision
}

func containsFold(list []string, v string) bool {
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

func (s *Stats) usageForScore(key string) *ModelDailyStats {
	if d := s.DailyModels[key]; d != nil {
		return d
	}
	return &ModelDailyStats{}
}

func (r *Rotator) score(m accounts.Meta, model, currentID string) float64 {
	r.resetIfStaleDayLocked(r.ensure(m.ID))
	limits := resolveTierQuotaLimits(r.cfg.tierQuotas, m.Tier, model)
	paid := r.isPaidModelFn != nil && r.isPaidModelFn(model)
	return r.scoreWithContext(m, normalizeModelKey(model), currentID, limits, paid, true, true, time.Now())
}

func (r *Rotator) scoreWithContext(m accounts.Meta, modelKey, currentID string, limits TierQuotaLimits, isPaid, hasUnderThresholdAlt, hasPaidNonTrialAlt bool, now time.Time) float64 {
	s := r.stats[m.ID]
	d := s.usageForScore(modelKey)
	exhaustion := quotaExhaustion(d, limits)
	tierWeight, ok := r.cfg.TierWeights[strings.ToLower(strings.TrimSpace(m.Tier))]
	if !ok {
		tierWeight = r.cfg.TierWeights["free"]
	}
	idleMinutes := 0.0
	if s.LastUsed != nil {
		if t, err := time.Parse("2006-01-02 15:04:05", *s.LastUsed); err == nil {
			idleMinutes = now.UTC().Sub(t).Minutes()
			if idleMinutes < 0 {
				idleMinutes = 0
			}
		}
	}
	dailyErrorPenalty := math.Min(200, float64(d.Errors)*20)
	score := exhaustion*1000 + tierWeight*150 + float64(d.Requests)*5 + float64(s.AuthErrors)*200 + dailyErrorPenalty
	isTrialOnPaid := isPaid && strings.EqualFold(strings.TrimSpace(m.Tier), "Pro_Trial")
	if isTrialOnPaid {
		score += 600
	}
	if d.DripMode {
		score += r.cfg.DripPenalty
	}
	networkAvoided := s.NetworkAvoidUntil > float64(now.Unix())
	if networkAvoided {
		score += 350
	}
	score -= math.Min(100, idleMinutes*0.5)
	healthyForSticky := !d.DripMode && s.AuthErrors == 0 && !networkAvoided && !(isTrialOnPaid && hasPaidNonTrialAlt)
	if r.cfg.Strategy == "sticky" && m.ID == currentID && healthyForSticky &&
		(exhaustion < r.cfg.StickinessThreshold || !hasUnderThresholdAlt) {
		score -= r.cfg.StickinessBonus
	}
	return score
}

// RecordRateLimited records a 429 and applies a cooldown clamped to Pacific midnight.
func (r *Rotator) RecordRateLimited(accountID, model string) {
	r.RecordRateLimitedWithInfo(accountID, model, nil)
}

// RecordRateLimitedWithInfo records a 429 using structured quota details when
// available, deduplicating concurrent 429s so cooldown escalation does not stack.
func (r *Rotator) RecordRateLimitedWithInfo(accountID, model string, info *domain.QuotaErrorInfo) {
	r.refreshConfig()
	r.mu.Lock()
	d := r.daily(accountID, model)
	observed := time.Now()
	nowUnix := float64(observed.Unix())
	d.lastRateLimitObserved = observed
	d.ConsecutiveCleanSuccess = 0
	s := r.ensure(accountID)
	nowText := observed.UTC().Format("2006-01-02 15:04:05")
	s.LastRateLimited = &nowText

	var explicitRetry *float64
	if info != nil && info.RetryAfterSeconds != nil && *info.RetryAfterSeconds > 0 {
		v := *info.RetryAfterSeconds
		explicitRetry = &v
	}
	if info != nil {
		if info.Metric != "" {
			d.LastLimitMetric = info.Metric
		}
		if info.Limit != nil {
			v := *info.Limit
			d.LastLimitValue = &v
		}
		if info.Unit != "" {
			d.LastLimitUnit = info.Unit
		}
		if info.Dimension != "" {
			d.LastLimitDimension = info.Dimension
		}
		if info.Description != "" {
			d.LastLimitReason = info.Description
		} else if info.RawMessage != "" {
			d.LastLimitReason = info.RawMessage
		}
		if explicitRetry != nil {
			v := *explicitRetry
			d.LastLimitRetryAfter = &v
		}
		d.LimitBadge = info.BadgeLabel()
	}

	// Concurrent 429 deduplication: while already cooling down, extend only if
	// the upstream explicitly requested a longer RetryAfter (or daily reset).
	if d.CooldownUntil > nowUnix {
		if info != nil && info.IsDaily {
			d.DripMode = true
			until := nowUnix + float64(max(1, secondsUntilPacificMidnight(observed)))
			if explicitRetry != nil && nowUnix+*explicitRetry > until {
				until = nowUnix + *explicitRetry
			}
			if until > d.CooldownUntil {
				d.CooldownUntil = until
			}
		} else if explicitRetry != nil {
			until := nowUnix + math.Max(1, *explicitRetry)
			if until > d.CooldownUntil {
				d.CooldownUntil = until
			}
		}
		r.stateGen++
		r.mu.Unlock()
		return
	}

	d.RateLimited++
	d.RateLimitedTotal++
	s.TotalRateLimited++
	maxCooldown := secondsUntilPacificMidnight(observed)

	var effective float64
	switch {
	case explicitRetry != nil && (info.IsDaily || *explicitRetry > 120 || info.Unit == "day" || info.Unit == "zero"):
		if info.IsDaily || *explicitRetry >= 300 {
			d.DripMode = true
		}
		effective = math.Max(1, *explicitRetry)
	case info != nil && info.IsDaily:
		d.DripMode = true
		effective = float64(max(1, maxCooldown))
	case info != nil && info.Unit == "minute":
		rawRetry := float64(r.cfg.Cooldowns.RateLimitedShort)
		if explicitRetry != nil {
			rawRetry = *explicitRetry + 0.5
		}
		effective = math.Min(math.Max(1, rawRetry), math.Min(120, float64(max(1, maxCooldown))))
	case info != nil && info.Unit == "zero":
		effective = math.Min(math.Max(60, float64(r.cfg.Cooldowns.RateLimitedDripExtended)), float64(max(1, maxCooldown)))
	case info != nil && info.Unit == "unknown":
		steps := []float64{60, 300, 900, 1800, 3600}
		idx := d.RateLimited - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(steps) {
			idx = len(steps) - 1
		}
		base := steps[idx]
		if explicitRetry != nil && *explicitRetry+0.5 > base {
			base = *explicitRetry + 0.5
		}
		if idx >= 2 {
			d.DripMode = true
		}
		effective = math.Min(base, float64(max(1, maxCooldown)))
	default:
		var duration int
		if d.DripMode {
			if d.RateLimited <= 4 {
				duration = r.cfg.Cooldowns.RateLimitedDrip
			} else {
				duration = r.cfg.Cooldowns.RateLimitedDripExtended
			}
		} else if d.RateLimited <= 2 {
			duration = r.cfg.Cooldowns.RateLimitedShort
		} else {
			d.DripMode = true
			duration = r.cfg.Cooldowns.RateLimitedDrip
		}
		if duration > maxCooldown {
			duration = maxCooldown
		}
		effective = float64(max(1, duration))
	}
	if effective < 1 {
		effective = 1
	}
	if effective > 48*3600 {
		effective = 48 * 3600
	}
	d.CooldownUntil = float64(observed.Add(time.Duration(math.Ceil(effective)) * time.Second).Unix())
	r.stateGen++
	r.mu.Unlock()
}

// RecordNetworkFault tracks transient upstream/transport faults for soft
// scheduling avoidance without touching model quota counters or cooldowns.
func (r *Rotator) RecordNetworkFault(accountID, model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.ensure(accountID)
	now := time.Now()
	s.lastNetworkFaultObserved = now
	s.NetworkFaults++
	nowText := now.UTC().Format("2006-01-02 15:04:05")
	s.LastNetworkFault = &nowText
	s.LastUsed = &nowText
	if s.NetworkFaults >= 2 {
		s.NetworkAvoidUntil = float64(now.Add(20 * time.Second).Unix())
	}
	if model != "" {
		d := r.daily(accountID, model)
		d.LastUsed = &nowText
	}
	r.stateGen++
}

// RecordAuthError increments the auth error penalty and failed attempt counters.
func (r *Rotator) RecordAuthError(accountID, model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.ensure(accountID)
	d := r.daily(accountID, model)
	observed := time.Now()
	s.lastAuthErrorObserved = observed
	s.AuthErrors++
	s.TotalRequests++
	s.TotalErrors++
	d.Requests++
	d.Errors++
	now := observed.UTC().Format("2006-01-02 15:04:05")
	s.LastAuthError = &now
	s.LastUsed = &now
	d.LastUsed = &now
	r.stateGen++
}

// RecordRateLimitedRequest records a 429 attempt request without incrementing error counts.
func (r *Rotator) RecordRateLimitedRequest(accountID, model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.ensure(accountID)
	d := r.daily(accountID, model)
	s.TotalRequests++
	d.Requests++
	now := nowTimestampUTC()
	s.LastUsed = &now
	d.LastUsed = &now
	r.stateGen++
}

// RecordSessionExpired marks an account session expired with bounded exponential
// backoff (30m -> 1h -> 2h -> 4h, capped at 6h) and deduplicates concurrent 401s.
func (r *Rotator) RecordSessionExpired(accountID string, expired bool) {
	r.mu.Lock()
	s := r.ensure(accountID)
	if expired {
		nowTime := time.Now()
		s.lastSessionExpiredObserved = nowTime
		now := nowTime.UTC().Format("2006-01-02 15:04:05")
		if s.isSessionExpiredActive(nowTime) {
			s.LastSessionExpired = &now
			r.stateGen++
			r.mu.Unlock()
			return
		}
		s.SessionExpired = true
		s.SessionExpiredCount++
		shift := min(s.SessionExpiredCount-1, 4)
		ttl := min(21600.0, 1800.0*float64(int(1)<<uint(shift)))
		s.LastSessionExpired = &now
		s.SessionExpiredUntil = float64(nowTime.Unix()) + ttl
	} else {
		s.SessionExpired = false
		s.LastSessionExpired = nil
		s.SessionExpiredUntil = 0
		s.SessionExpiredCount = 0
	}
	r.stateGen++
	r.mu.Unlock()
	r.flushState()
}

// ClearSessionExpired clears only the login-expired and auth-error isolation
// state while strictly preserving active 429 cooldowns and drip mode.
func (r *Rotator) ClearSessionExpired(accountID string) bool {
	r.mu.Lock()
	s, ok := r.stats[accountID]
	if !ok || s == nil {
		r.mu.Unlock()
		return false
	}
	changed := s.SessionExpired || s.LastSessionExpired != nil || s.SessionExpiredUntil > 0 || s.SessionExpiredCount > 0 || s.AuthErrors > 0 || s.LastAuthError != nil
	if changed {
		s.SessionExpired = false
		s.LastSessionExpired = nil
		s.SessionExpiredUntil = 0
		s.SessionExpiredCount = 0
		s.AuthErrors = 0
		s.LastAuthError = nil
		r.stateGen++
	}
	r.mu.Unlock()
	if changed {
		r.flushState()
	}
	return changed
}

// RecordOutcome records request counters, success cooldown clearing, and token
// usage in a single lock acquisition.
func (r *Rotator) RecordOutcome(accountID, model string, success bool, usage map[string]any) {
	r.RecordAttemptOutcome(accountID, model, time.Now(), success, usage)
}

// RecordAttemptOutcome prevents in-flight requests from clearing a quota or
// authentication failure observed after that attempt began.
func (r *Rotator) RecordAttemptOutcome(accountID, model string, started time.Time, success bool, usage map[string]any) {
	r.mu.Lock()
	d := r.daily(accountID, model)
	d.Requests++
	s := r.ensure(accountID)
	if success {
		d.Success++
		s.TotalSuccess++
		if !started.Before(s.lastNetworkFaultObserved) {
			s.NetworkFaults = 0
			s.NetworkAvoidUntil = 0
		}
		if !started.Before(d.lastRateLimitObserved) {
			d.CooldownUntil = 0
			d.LastLimitMetric = ""
			d.LastLimitValue = nil
			d.LastLimitUnit = ""
			d.LastLimitDimension = ""
			d.LastLimitReason = ""
			d.LastLimitRetryAfter = nil
			d.LimitBadge = ""
			if !d.DripMode {
				d.RateLimited = 0
				d.ConsecutiveCleanSuccess = 0
			} else {
				d.ConsecutiveCleanSuccess++
				if d.ConsecutiveCleanSuccess >= DripExitSuccesses {
					d.DripMode = false
					d.RateLimited = 0
					d.ConsecutiveCleanSuccess = 0
				}
			}
		}
		if !started.Before(s.lastAuthErrorObserved) {
			s.AuthErrors = 0
		}
		if s.SessionExpired && !started.Before(s.lastSessionExpiredObserved) {
			s.SessionExpired = false
			s.LastSessionExpired = nil
			s.SessionExpiredUntil = 0
			s.SessionExpiredCount = 0
		}
		if len(usage) > 0 {
			prompt, _ := asInt(usage["prompt_tokens"])
			completion, _ := asInt(usage["completion_tokens"])
			total, _ := asInt(usage["total_tokens"])
			cached, _ := asInt(usage["cached_tokens"])
			reasoning, _ := asInt(usage["reasoning_tokens"])
			if details, ok := usage["completion_tokens_details"].(map[string]any); ok {
				if n, ok := asInt(details["reasoning_tokens"]); ok {
					reasoning = n
				}
			}
			d.addUsage(prompt, completion, reasoning, cached, total)
		}
	} else {
		d.Errors++
		d.ConsecutiveCleanSuccess = 0
		s.TotalErrors++
	}
	s.TotalRequests++
	now := nowTimestampUTC()
	s.LastUsed = &now
	d.LastUsed = &now
	r.stateGen++
	r.mu.Unlock()
}

func (d *ModelDailyStats) addUsage(prompt, completion, reasoning, cached, total int) {
	// Match the model and history reports for partial usage snapshots.
	// Cached and reasoning tokens are already part of input and output.
	if total == 0 {
		total = prompt + completion
	}
	d.PromptTokens += prompt
	d.CompletionTokens += completion
	d.ReasoningTokens += reasoning
	d.CachedTokens += cached
	d.TotalTokens += total
}

// ClearCooldown resets cooldown, auth-error, network-fault, and (when model == "") session-expired state.
func (r *Rotator) ClearCooldown(accountID, model string) []string {
	return r.clearCooldown(accountID, model, false)
}

// ClearCooldownPreserveDrip clears expired/session locks while strictly preserving
// active 429 cooldown windows, rate-limit counts, and drip mode.
func (r *Rotator) ClearCooldownPreserveDrip(accountID, model string) []string {
	return r.clearCooldown(accountID, model, true)
}

func (r *Rotator) clearCooldown(accountID, model string, preserveDrip bool) []string {
	family := map[string]bool{}
	if model != "" {
		r.mu.Lock()
		lookup := r.quotaSiblingsFn
		r.mu.Unlock()
		for _, key := range quotaSiblings(lookup, model) {
			family[key] = true
		}
	}
	r.mu.Lock()
	now := float64(time.Now().Unix())
	seen := map[string]bool{}
	var touched []string
	markTouched := func(id string) {
		if !seen[id] {
			seen[id] = true
			touched = append(touched, id)
		}
	}
	for id, s := range r.stats {
		if s == nil {
			continue
		}
		if accountID != "" && id != accountID {
			continue
		}
		if model == "" {
			if s.SessionExpired || s.LastSessionExpired != nil || s.SessionExpiredUntil > 0 || s.SessionExpiredCount > 0 || s.AuthErrors > 0 || s.LastAuthError != nil || s.NetworkAvoidUntil > 0 || (!preserveDrip && s.NetworkFaults > 0) {
				s.SessionExpired = false
				s.LastSessionExpired = nil
				s.SessionExpiredUntil = 0
				s.SessionExpiredCount = 0
				s.AuthErrors = 0
				s.LastAuthError = nil
				s.NetworkAvoidUntil = 0
				if !preserveDrip {
					s.NetworkFaults = 0
					if len(s.UnsupportedModels) > 0 {
						s.UnsupportedModels = nil
					}
				}
				markTouched(id)
			} else if !preserveDrip && len(s.UnsupportedModels) > 0 {
				s.UnsupportedModels = nil
				markTouched(id)
			}
		} else {
			if s.AuthErrors > 0 || s.NetworkAvoidUntil > 0 {
				s.AuthErrors = 0
				s.NetworkAvoidUntil = 0
				markTouched(id)
			}
			if !preserveDrip && len(s.UnsupportedModels) > 0 {
				norm := normalizeModelKey(model)
				if _, ok := s.UnsupportedModels[norm]; ok {
					delete(s.UnsupportedModels, norm)
					if len(s.UnsupportedModels) == 0 {
						s.UnsupportedModels = nil
					}
					markTouched(id)
				}
			}
		}
		for key, d := range s.DailyModels {
			if d == nil {
				continue
			}
			if model != "" && !family[key] {
				continue
			}
			if preserveDrip {
				if d.CooldownUntil > 0 && d.CooldownUntil <= now {
					d.CooldownUntil = 0
					markTouched(id)
				}
				continue
			}
			d.CooldownUntil = 0
			d.RateLimited = 0
			d.DripMode = false
			d.ConsecutiveCleanSuccess = 0
			d.LastLimitMetric = ""
			d.LastLimitValue = nil
			d.LastLimitUnit = ""
			d.LastLimitDimension = ""
			d.LastLimitReason = ""
			d.LastLimitRetryAfter = nil
			d.LimitBadge = ""
			markTouched(id)
		}
	}
	sort.Strings(touched)
	if len(touched) > 0 {
		r.stateGen++
	}
	r.mu.Unlock()
	r.flushState()
	return touched
}

// RemoveAccount removes persisted and in-memory scheduler stats for accountID.
func (r *Rotator) RemoveAccount(accountID string) bool {
	if accountID == "" {
		return false
	}
	r.mu.Lock()
	_, existed := r.stats[accountID]
	if existed {
		delete(r.stats, accountID)
		r.stateGen++
	}
	r.mu.Unlock()
	if existed {
		r.flushState()
	}
	return existed
}

// CleanupGhosts removes state for accounts that no longer exist.
func (r *Rotator) CleanupGhosts() (int, []string) {
	existing := map[string]bool{}
	for _, m := range r.store.List() {
		existing[m.ID] = true
	}
	r.mu.Lock()
	removed := []string{}
	for id := range r.stats {
		if !existing[id] {
			delete(r.stats, id)
			removed = append(removed, id)
		}
	}
	sort.Strings(removed)
	if len(removed) > 0 {
		r.stateGen++
	}
	r.mu.Unlock()
	r.flushState()
	return len(removed), removed
}

func accountAvailability(m accounts.HealthMeta, expired, hasCooldown bool) (string, bool) {
	if !m.Enabled || m.VerificationRequired {
		return "disabled", false
	}
	if expired {
		return "expired", false
	}
	if hasCooldown {
		return "partial", true
	}
	return "ready", true
}

// AccountHealth preserves the six fields and sorted key order of the
// dashboard summary. Availability does not check credentials on disk.
type AccountHealth struct {
	Availability         string `json:"availability"`
	Enabled              bool   `json:"enabled"`
	ID                   string `json:"id"`
	IsAvailable          bool   `json:"is_available"`
	SessionExpired       bool   `json:"session_expired"`
	VerificationRequired bool   `json:"verification_required"`
}

// HealthSummary uses the caller's account snapshot, or the scheduler's
// registry if none is provided. Without a scheduler no sessions are marked expired.
func (r *Rotator) HealthSummary(all []accounts.HealthMeta) map[string]AccountHealth {
	if r == nil {
		return nil
	}
	if all == nil {
		all = r.store.HealthList()
	}
	out := make(map[string]AccountHealth, len(all))
	if len(all) == 0 {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	nowUnix, today := float64(now.Unix()), pacificDateKey(now)
	for _, m := range all {
		s := r.ensure(m.ID)
		resetIfStaleDay(s, today)
		hasCooldown := false
		for _, d := range s.DailyModels {
			if d != nil && d.CooldownUntil > nowUnix {
				hasCooldown = true
				break
			}
		}
		expired := s.isSessionExpiredActive(now)
		availability, isAvail := accountAvailability(m, expired, hasCooldown)
		out[m.ID] = AccountHealth{
			ID: m.ID, Enabled: m.Enabled, VerificationRequired: m.VerificationRequired,
			Availability: availability, IsAvailable: isAvail, SessionExpired: expired,
		}
	}
	return out
}

// AccountStatus is the full account row shared by /rotation and /stats.
// Keep fields in sorted JSON key order, including nulls and empty maps.
type AccountStatus struct {
	AuthErrors                int                              `json:"auth_errors"`
	AuthUser                  string                           `json:"auth_user"`
	Availability              string                           `json:"availability"`
	CooldownRemaining         int                              `json:"cooldown_remaining"`
	Email                     *string                          `json:"email"`
	Enabled                   bool                             `json:"enabled"`
	Errors                    int                              `json:"errors"`
	Group                     string                           `json:"group"`
	IsAvailable               bool                             `json:"is_available"`
	LastRateLimited           *string                          `json:"last_rate_limited"`
	LastUsed                  *string                          `json:"last_used"`
	ModelCooldowns            map[string]int                   `json:"model_cooldowns"`
	ModelDripMode             map[string]bool                  `json:"model_drip_mode"`
	ModelRateLimited          map[string]int                   `json:"model_rate_limited"`
	ModelRequests             map[string]int                   `json:"model_requests"`
	Name                      string                           `json:"name"`
	NetworkAvoidUntil         float64                          `json:"network_avoid_until,omitempty"`
	Notes                     string                           `json:"notes"`
	RateLimited               int                              `json:"rate_limited"`
	Requests                  int                              `json:"requests"`
	SessionExpired            bool                             `json:"session_expired"`
	SessionExpiredUntil       float64                          `json:"session_expired_until,omitempty"`
	Success                   int                              `json:"success"`
	Tier                      string                           `json:"tier"`
	TodayModels               map[string]*ModelReport          `json:"today_models"`
	TodayTotalRateLimited     int                              `json:"today_total_rate_limited"`
	TodayTotalReasoningTokens int                              `json:"today_total_reasoning_tokens"`
	TodayTotalRequests        int                              `json:"today_total_requests"`
	TodayTotalSuccess         int                              `json:"today_total_success"`
	TodayTotalTokens          int                              `json:"today_total_tokens"`
	UnsupportedModels         map[string]UnsupportedModelEntry `json:"unsupported_models,omitempty"`
	VerificationRequired      bool                             `json:"verification_required"`
}

// AllStats returns the full scheduling report.
func (r *Rotator) AllStats() map[string]AccountStatus {
	return r.ReportAccounts(nil).Accounts
}

// ModelReport is the stable /rotation and /stats today_models entry.
// Keep the same JSON field order as the former sorted map.
type ModelReport struct {
	CachedTokens     int     `json:"cached_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	Quota            int     `json:"configured_quota"`
	Cooldown         int     `json:"cooldown_remaining"`
	CooldownUntil    float64 `json:"cooldown_until"`
	DailyTokenLimit  int     `json:"daily_token_limit,omitempty"`
	DripMode         bool    `json:"drip_mode"`
	Errors           int     `json:"errors"`
	Available        bool    `json:"is_available"`
	LastLimitReason  string  `json:"last_limit_reason,omitempty"`
	LimitBadge       string  `json:"limit_badge,omitempty"`
	PromptTokens     int     `json:"prompt_tokens"`
	UsedPercent      float64 `json:"quota_used_percent"`
	RateLimited      int     `json:"rate_limited"`
	ReasoningTokens  int     `json:"reasoning_tokens"`
	Requests         int     `json:"requests"`
	SharedFrom       string  `json:"shared_cooldown_from"`
	Success          int     `json:"success"`
	TotalTokens      int     `json:"total_tokens"`
}

// AccountReport shares one config revision and one quota calculation per
// tier/model pair across the scheduling report and its dashboard projections.
// It belongs to the caller of ReportAccounts and is not shared across requests.
type AccountReport struct {
	Accounts    map[string]AccountStatus
	Strategy    string
	rules       map[string]any
	quotaLimits map[[2]string]TierQuotaLimits
	nowUnix     float64
	lookup      func(string) []string
	groups      map[string][]string
	snapshot    map[string]*Stats
}

// Quota returns the displayed request limit from this report's config revision.
func (p *AccountReport) Quota(tier, model string) int {
	return p.QuotaLimits(tier, model).DailyLimit
}

// QuotaLimits returns the displayed request and token limits from this report's config revision.
func (p *AccountReport) QuotaLimits(tier, model string) TierQuotaLimits {
	if p.rules == nil {
		return resolveTierQuotaLimits(nil, tier, model)
	}
	key := [2]string{tier, model}
	limits, ok := p.quotaLimits[key]
	if !ok {
		limits = resolveTierQuotaLimits(p.rules, tier, model)
		if p.quotaLimits == nil {
			p.quotaLimits = make(map[[2]string]TierQuotaLimits)
		}
		p.quotaLimits[key] = limits
	}
	return limits
}

func (p *AccountReport) cooldown(s *Stats, model string) (int, float64, string) {
	group, ok := p.groups[model]
	if !ok {
		group = quotaSiblings(p.lookup, model)
		p.groups[model] = group
	}
	until, source := s.familyCooldown(group)
	rem := max(0, int(math.Ceil(until-p.nowUnix)))
	if rem == 0 || source == group[0] {
		source = ""
	}
	return rem, until, source
}

// DailyUsage includes the shared cooldown even when only a sibling model was
// used today. Never invent requests or add idle models to today_models.
func (p *AccountReport) DailyUsage(m *accounts.Meta, model string) ModelReport {
	model = normalizeModelKey(model)
	status := p.Accounts[m.ID]
	if row := status.TodayModels[model]; row != nil {
		return *row
	}
	limits := p.QuotaLimits(m.Tier, model)
	idle := ModelReport{Quota: limits.DailyLimit, DailyTokenLimit: limits.DailyTokenLimit}
	if status.CooldownRemaining > 0 {
		idle.Cooldown, idle.CooldownUntil, idle.SharedFrom = p.cooldown(p.snapshot[m.ID], model)
	}
	_, unsupported := status.UnsupportedModels[model]
	idle.Available = m.Enabled && !m.VerificationRequired && !status.SessionExpired && idle.Cooldown == 0 && !unsupported
	return idle
}

// ReportAccounts uses one account list for scheduling and its projections.
// With nil metadata use the scheduler's store. A nil scheduler still supplies
// the configured limits for the stats-only view.
func (r *Rotator) ReportAccounts(all []accounts.Meta) *AccountReport {
	if all == nil && r != nil {
		all = r.store.List()
	}
	report := &AccountReport{Accounts: make(map[string]AccountStatus, len(all)), Strategy: "sticky"}
	if r == nil {
		if len(all) > 0 {
			report.rules, _ = config.Get()["tier_quotas"].(map[string]any)
		}
		return report
	}
	r.refreshConfig()
	report.groups = make(map[string][]string)
	report.snapshot = make(map[string]*Stats, len(all))
	// Capture counters and configuration together. Discovery, rule matching
	// and building the response must not hold up recording new outcomes.
	r.mu.Lock()
	report.Strategy = strategyName(r.cfg.Strategy)
	report.rules = r.cfg.tierQuotas
	report.lookup = r.quotaSiblingsFn
	now := time.Now()
	report.nowUnix = float64(now.Unix())
	todayLA := pacificDateKey(now)
	for _, m := range all {
		s := r.ensure(m.ID)
		resetIfStaleDay(s, todayLA)
		report.snapshot[m.ID] = cloneStats(s)
	}
	r.mu.Unlock()

	for _, m := range all {
		s := report.snapshot[m.ID]
		// The report owns these rows together. Index one contiguous slice
		// rather than allocating and copying a large map value per model.
		rows := make([]ModelReport, 0, len(s.DailyModels))
		today := make(map[string]*ModelReport, len(s.DailyModels))
		modelCooldowns := map[string]int{}
		modelRequests := make(map[string]int, len(s.DailyModels))
		modelRateLimited := map[string]int{}
		modelDripMode := map[string]bool{}
		var todayRequests, todayTokens, todayReasoningTokens, todaySuccess, todayRateLimited int
		maxCooldown := 0
		expired := s.isSessionExpiredActive(now)
		accountReady := m.Enabled && !m.VerificationRequired && !expired
		// This map belongs to the snapshot. Filter it once for both existing
		// daily rows and idle models queried later through DailyUsage.
		maps.DeleteFunc(s.UnsupportedModels, func(_ string, entry UnsupportedModelEntry) bool {
			return entry.Until > 0 && report.nowUnix >= entry.Until
		})
		for key, d := range s.DailyModels {
			if d == nil {
				continue
			}
			limits := report.QuotaLimits(m.Tier, key)
			quota := limits.DailyLimit
			quotaPct := 0.0
			if quota > 0 || limits.DailyTokenLimit > 0 {
				quotaPct = math.Round((quotaExhaustion(d, limits)*100)*10) / 10
			}
			rem, effectiveUntil, source := report.cooldown(s, key)
			if rem > 0 {
				modelCooldowns[key] = rem
				maxCooldown = max(maxCooldown, rem)
			}
			rlCount := d.RateLimitedTotal
			if rlCount == 0 && d.RateLimited > 0 {
				rlCount = d.RateLimited
			}
			_, unsupported := s.UnsupportedModels[key]
			rows = append(rows, ModelReport{
				Requests: d.Requests, Success: d.Success, RateLimited: rlCount, Errors: d.Errors,
				PromptTokens: d.PromptTokens, CompletionTokens: d.CompletionTokens, ReasoningTokens: d.ReasoningTokens,
				CachedTokens: d.CachedTokens, TotalTokens: d.TotalTokens, Quota: quota, DailyTokenLimit: limits.DailyTokenLimit, UsedPercent: quotaPct,
				Cooldown: rem, CooldownUntil: effectiveUntil, SharedFrom: source, DripMode: d.DripMode,
				LimitBadge: d.LimitBadge, LastLimitReason: d.LastLimitReason,
				Available: accountReady && rem == 0 && !unsupported,
			})
			today[key] = &rows[len(rows)-1]
			modelRequests[key] = d.Requests
			if rlCount > 0 {
				modelRateLimited[key] = rlCount
			}
			if d.DripMode {
				modelDripMode[key] = true
			}
			todayRequests += d.Requests
			todaySuccess += d.Success
			todayRateLimited += rlCount
			todayTokens += d.TotalTokens
			todayReasoningTokens += d.ReasoningTokens
		}
		availability, isAvail := accountAvailability(m.HealthMeta(), expired, len(modelCooldowns) > 0)
		var expiredUntil, networkAvoidUntil float64
		if expired && s.SessionExpiredUntil > report.nowUnix {
			expiredUntil = s.SessionExpiredUntil
		}
		if s.NetworkAvoidUntil > report.nowUnix {
			networkAvoidUntil = s.NetworkAvoidUntil
		}
		report.Accounts[m.ID] = AccountStatus{
			Name: m.Name, Email: m.Email, AuthUser: m.AuthUser, Tier: m.Tier,
			Enabled: m.Enabled, VerificationRequired: m.VerificationRequired,
			Group: m.Group, Notes: m.Notes, Requests: s.TotalRequests,
			Success: s.TotalSuccess, RateLimited: s.TotalRateLimited, Errors: s.TotalErrors,
			TodayTotalRequests: todayRequests, TodayTotalSuccess: todaySuccess,
			TodayTotalRateLimited: todayRateLimited, TodayTotalTokens: todayTokens,
			TodayTotalReasoningTokens: todayReasoningTokens,
			LastUsed:                  s.LastUsed, LastRateLimited: s.LastRateLimited,
			IsAvailable: isAvail, Availability: availability,
			SessionExpired: expired, SessionExpiredUntil: expiredUntil,
			NetworkAvoidUntil: networkAvoidUntil, AuthErrors: s.AuthErrors,
			CooldownRemaining: maxCooldown, ModelCooldowns: modelCooldowns,
			ModelRequests: modelRequests, ModelRateLimited: modelRateLimited,
			ModelDripMode: modelDripMode, TodayModels: today,
			UnsupportedModels: s.UnsupportedModels,
		}
	}
	return report
}

func stringSliceQuota(v any) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, x := range list {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func isSpecializedRuleKey(ruleKey string) bool {
	k := strings.ToLower(ruleKey)
	for _, token := range []string{"tts", "image", "imagen", "nano-banana", "video", "veo", "music", "lyria", "argon", "neon", "carbon", "hydrogen", "helium", "audio"} {
		if strings.Contains(k, token) {
			return true
		}
	}
	return false
}

func quotaRuleMatchPriority(ruleKey string, match any, normModel string) (int, int, bool) {
	switch mm := match.(type) {
	case string:
		pattern := strings.TrimPrefix(strings.TrimSpace(strings.ToLower(mm)), "models/")
		if pattern == "" {
			return 0, 0, false
		}
		if !strings.ContainsAny(pattern, "*?[") {
			if normModel == pattern {
				return 0, len(pattern), true
			}
			return 0, 0, false
		}
		if ok, err := path.Match(pattern, normModel); err == nil && ok {
			return 2, len(pattern), true
		}
		return 0, 0, false
	case map[string]any:
		for _, s := range stringSliceQuota(mm["exact"]) {
			pat := strings.TrimPrefix(strings.TrimSpace(strings.ToLower(s)), "models/")
			if pat != "" && normModel == pat {
				return 0, len(pat), true
			}
		}
		bestLen := 0
		for _, s := range stringSliceQuota(mm["prefixes"]) {
			pat := strings.TrimPrefix(strings.TrimSpace(strings.ToLower(s)), "models/")
			if pat != "" && strings.HasPrefix(normModel, pat) && len(pat) > bestLen {
				bestLen = len(pat)
			}
		}
		if bestLen > 0 {
			if isSpecializedRuleKey(ruleKey) {
				return 1, bestLen, true
			}
			return 2, bestLen, true
		}
		bestLen = 0
		for _, s := range stringSliceQuota(mm["contains"]) {
			pat := strings.TrimPrefix(strings.TrimSpace(strings.ToLower(s)), "models/")
			if pat != "" && strings.Contains(normModel, pat) && len(pat) > bestLen {
				bestLen = len(pat)
			}
		}
		if bestLen > 0 {
			if isSpecializedRuleKey(ruleKey) {
				return 1, bestLen, true
			}
			return 3, bestLen, true
		}
		return 0, 0, false
	default:
		return 0, 0, false
	}
}
