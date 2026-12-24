package accounts

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/logging"
)

const (
	maxKeepaliveErrors       = 20
	keepaliveStaleTakeover   = 10 * time.Minute
	keepalivePerAccountPause = 300 * time.Millisecond
)

// KeepaliveAccountState holds the latest renewal outcome for one account.
type KeepaliveAccountState struct {
	OK        bool    `json:"ok"`
	Skipped   bool    `json:"skipped,omitempty"`
	Changed   bool    `json:"changed"`
	Status    int     `json:"status,omitempty"`
	Error     string  `json:"error,omitempty"`
	Note      string  `json:"note,omitempty"`
	CheckedAt float64 `json:"checked_at,omitempty"`
	CheckedTx string  `json:"checked_at_text,omitempty"`
	LastOKAt  float64 `json:"last_ok_at,omitempty"`
	LastOKTx  string  `json:"last_ok_text,omitempty"`
	ErrorAt   float64 `json:"error_at,omitempty"`
	ErrorTx   string  `json:"error_at_text,omitempty"`
}

// KeepaliveErrorEntry records one recent cookie renewal error.
type KeepaliveErrorEntry struct {
	AccountID string `json:"account_id"`
	Time      string `json:"time"`
	Error     string `json:"error"`
}

// KeepaliveRow combines account metadata with its latest keepalive state.
type KeepaliveRow struct {
	ID                   string   `json:"id"`
	Email                *string  `json:"email,omitempty"`
	AuthUser             string   `json:"auth_user"`
	Enabled              bool     `json:"enabled"`
	VerificationRequired bool     `json:"needs_verification"`
	RotatedAt            *float64 `json:"rotated_at,omitempty"`
	AgeMinutes           *float64 `json:"age_minutes,omitempty"`
	KeepaliveAccountState
}

// KeepaliveSnapshot is the JSON payload exposed to the management UI.
type KeepaliveSnapshot struct {
	Running        bool                             `json:"running"`
	LastRun        *float64                         `json:"last_run,omitempty"`
	LastRunText    string                           `json:"last_run_text,omitempty"`
	LastDurationMs *float64                         `json:"last_duration_ms,omitempty"`
	OK             int                              `json:"ok"`
	Skipped        int                              `json:"skipped"`
	Failed         int                              `json:"failed"`
	Changed        int                              `json:"changed"`
	Errors         []KeepaliveErrorEntry            `json:"errors"`
	Accounts       map[string]KeepaliveAccountState `json:"accounts"`
	Rows           []KeepaliveRow                   `json:"rows"`
	Config         config.CookieKeepaliveSettings   `json:"config"`
}

// KeepaliveRefreshResult describes one account refresh attempt.
type KeepaliveRefreshResult struct {
	OK      bool     `json:"ok"`
	Skipped bool     `json:"skipped,omitempty"`
	Stale   bool     `json:"stale,omitempty"`
	Status  int      `json:"status,omitempty"`
	Changed bool     `json:"changed"`
	Updated []string `json:"updated"`
	Note    string   `json:"note,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// KeepaliveBatchResult describes a batch refresh run.
type KeepaliveBatchResult struct {
	OK           bool                              `json:"ok"`
	OkCount      int                               `json:"ok_count"`
	SkippedCount int                               `json:"skipped_count"`
	FailedCount  int                               `json:"failed_count"`
	ChangedCount int                               `json:"changed_count"`
	Results      map[string]KeepaliveRefreshResult `json:"results"`
	Summary      string                            `json:"summary,omitempty"`
	Error        string                            `json:"error,omitempty"`
}

// CookieCommitter commits rotated cookies to both storage and any live session.
type CookieCommitter func(id string, before, updated map[string]string) ([]string, error)

// KeepaliveManager coordinates automatic and manual cookie rotation + warmup
// probe cycles with generation-safe commits and per-account observability.
type KeepaliveManager struct {
	store          *Store
	commit         CookieCommitter
	globalProxyFn  func() string
	onRecovered    func(accountID string)
	onSessionState func(accountID string, expired bool)

	mu             sync.Mutex
	running        bool
	runningSince   time.Time
	lastRun        float64
	lastRunText    string
	lastDurationMs float64
	hasLastRun     bool
	okCount        int
	skippedCount   int
	failedCount    int
	changedCount   int
	errors         []KeepaliveErrorEntry
	states         map[string]KeepaliveAccountState
	wake           chan struct{}
}

// NewKeepaliveManager constructs a KeepaliveManager bound to an account store.
func NewKeepaliveManager(
	store *Store,
	commit CookieCommitter,
	globalProxyFn func() string,
	onRecovered func(accountID string),
	onSessionState func(accountID string, expired bool),
) *KeepaliveManager {
	if commit == nil && store != nil {
		commit = store.CommitCookieRotation
	}
	return &KeepaliveManager{
		store:          store,
		commit:         commit,
		globalProxyFn:  globalProxyFn,
		onRecovered:    onRecovered,
		onSessionState: onSessionState,
		states:         map[string]KeepaliveAccountState{},
		wake:           make(chan struct{}, 1),
	}
}

// NotifyConfigChanged wakes the background loop so updated intervals or
// enabled flags apply immediately.
func (m *KeepaliveManager) NotifyConfigChanged() {
	if m == nil {
		return
	}
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func formatKeepaliveTime(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04:05")
}

func (m *KeepaliveManager) record(accountID string, res KeepaliveRefreshResult) {
	now := time.Now()
	ts := float64(now.UnixMilli()) / 1000.0
	text := formatKeepaliveTime(now)
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.states[accountID]
	entry.OK = res.OK
	entry.Skipped = res.Skipped
	entry.Changed = res.Changed
	entry.Status = res.Status
	entry.Note = res.Note
	entry.CheckedAt = ts
	entry.CheckedTx = text
	if res.OK {
		entry.LastOKAt = ts
		entry.LastOKTx = text
		entry.Error = ""
	} else if !res.Skipped {
		errMsg := logging.RedactText(res.Error)
		if errMsg == "" {
			errMsg = logging.RedactText(res.Note)
		}
		if errMsg == "" {
			errMsg = "未知错误"
		}
		entry.Error = errMsg
		entry.ErrorAt = ts
		entry.ErrorTx = text
		m.errors = append(m.errors, KeepaliveErrorEntry{
			AccountID: accountID,
			Time:      text,
			Error:     errMsg,
		})
		if len(m.errors) > maxKeepaliveErrors {
			m.errors = append([]KeepaliveErrorEntry(nil), m.errors[len(m.errors)-maxKeepaliveErrors:]...)
		}
	}
	m.states[accountID] = entry
}

// Snapshot returns the current keepalive status and per-account cookie age.
func (m *KeepaliveManager) Snapshot() KeepaliveSnapshot {
	cfg := config.CookieKeepalive()
	snap := KeepaliveSnapshot{
		Errors:   []KeepaliveErrorEntry{},
		Accounts: map[string]KeepaliveAccountState{},
		Rows:     []KeepaliveRow{},
		Config:   cfg,
	}
	if m == nil {
		return snap
	}
	now := float64(time.Now().Unix())
	m.mu.Lock()
	snap.Running = m.running
	snap.OK = m.okCount
	snap.Skipped = m.skippedCount
	snap.Failed = m.failedCount
	snap.Changed = m.changedCount
	if m.hasLastRun {
		lr := m.lastRun
		ld := m.lastDurationMs
		snap.LastRun = &lr
		snap.LastRunText = m.lastRunText
		snap.LastDurationMs = &ld
	}
	snap.Errors = append([]KeepaliveErrorEntry{}, m.errors...)
	for k, v := range m.states {
		snap.Accounts[k] = v
	}
	m.mu.Unlock()

	if m.store != nil {
		for _, meta := range m.store.List() {
			row := KeepaliveRow{
				ID:                   meta.ID,
				Email:                meta.Email,
				AuthUser:             meta.AuthUser,
				Enabled:              meta.Enabled,
				VerificationRequired: meta.VerificationRequired,
				RotatedAt:            meta.LastRotatedAt,
			}
			if meta.LastRotatedAt != nil && *meta.LastRotatedAt > 0 {
				age := math.Round(((now-*meta.LastRotatedAt)/60.0)*10) / 10
				if age < 0 {
					age = 0
				}
				row.AgeMinutes = &age
			}
			if st, ok := snap.Accounts[meta.ID]; ok {
				row.KeepaliveAccountState = st
			}
			snap.Rows = append(snap.Rows, row)
		}
	}
	return snap
}

func (m *KeepaliveManager) effectiveProxy(meta Meta) string {
	if meta.ProxyURL != nil && strings.TrimSpace(*meta.ProxyURL) != "" {
		return strings.TrimSpace(*meta.ProxyURL)
	}
	if m.globalProxyFn != nil {
		return strings.TrimSpace(m.globalProxyFn())
	}
	return ""
}

// RefreshAccount runs RotateCookies (when allowed and seed present) followed by
// WarmupSession so rolling Set-Cookie headers are captured and stale session
// expirations are cleared without ever clearing 429 cooldowns/drip state.
func (m *KeepaliveManager) RefreshAccount(ctx context.Context, accountID, reason string, force bool) KeepaliveRefreshResult {
	if m == nil || m.store == nil {
		return KeepaliveRefreshResult{Error: "服务未初始化"}
	}
	meta, before, err := m.store.LoadCredentials(accountID)
	if err != nil {
		res := KeepaliveRefreshResult{Error: "账号不存在或无法读取凭据"}
		if errors.Is(err, ErrAccountNotFound) {
			res.Error = "账号不存在"
		}
		m.record(accountID, res)
		return res
	}
	if meta.VerificationRequired && !force {
		res := KeepaliveRefreshResult{Error: "账号需要身份验证，请先完成验证"}
		m.record(accountID, res)
		return res
	}
	if len(before) == 0 {
		res := KeepaliveRefreshResult{Error: "Cookie 为空"}
		m.record(accountID, res)
		return res
	}

	proxy := m.effectiveProxy(meta)
	cfg := config.CookieKeepalive()
	allowRotate := cfg.AllowDirectRotate || (reason == "manual" && force)

	var (
		ok           bool
		changed      bool
		status       int
		updatedKeys  []string
		rotateErr    error
		rotateFailed bool
		skippedSeed  bool
		notes        []string
	)
	current := before

	if allowRotate {
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		updated, rerr := RotateCookies(rctx, current, proxy)
		cancel()
		switch {
		case errors.Is(rerr, ErrMissingRotationSeed):
			skippedSeed = true
			notes = append(notes, "缺少滚动种子 Cookie，已跳过 RotateCookies 改走页面预热")
		case rerr != nil:
			rotateErr = rerr
			rotateFailed = true
			var httpErr *HTTPStatusError
			if errors.As(rerr, &httpErr) {
				status = httpErr.Status
			}
			notes = append(notes, fmt.Sprintf("RotateCookies: %s", logging.RedactText(rerr.Error())))
		default:
			ok = true
			status = http.StatusOK
			if m.commit != nil {
				committed, cerr := m.commit(accountID, current, updated)
				if errors.Is(cerr, ErrCookiesChanged) {
					res := KeepaliveRefreshResult{
						OK:    true,
						Stale: true,
						Note:  "检测到新导入凭证，已跳过旧续期回写",
					}
					m.record(accountID, res)
					return res
				}
				if cerr != nil && !errors.Is(cerr, ErrAccountNotFound) {
					res := KeepaliveRefreshResult{Status: status, Error: logging.RedactText(cerr.Error())}
					m.record(accountID, res)
					return res
				}
				if len(committed) > 0 {
					changed = true
					updatedKeys = append(updatedKeys, committed...)
				}
				if reloaded, lerr := m.store.LoadCookies(accountID); lerr == nil && len(reloaded) > 0 {
					current = reloaded
				}
			}
		}
	} else {
		notes = append(notes, "已禁用直连 RotateCookies，仅执行页面预热探活")
	}

	wctx, wcancel := context.WithTimeout(ctx, 15*time.Second)
	warm, werr := WarmupSession(wctx, current, proxy)
	wcancel()
	if werr != nil {
		if !ok {
			res := KeepaliveRefreshResult{
				Status: status,
				Note:   "网络异常，无法连接 Google 验证会话",
				Error:  logging.RedactText(werr.Error()),
			}
			if rotateErr != nil && status != 0 {
				res.Error = logging.RedactText(rotateErr.Error()) + "; " + res.Error
			}
			m.record(accountID, res)
			return res
		}
		notes = append(notes, "页面预热网络异常（RotateCookies 已成功）")
	} else {
		if warm.Status > 0 && (status == 0 || !warm.Alive) {
			status = warm.Status
		}
		if len(warm.Updated) > 0 && m.commit != nil {
			committed, cerr := m.commit(accountID, current, warm.Updated)
			if errors.Is(cerr, ErrCookiesChanged) {
				res := KeepaliveRefreshResult{
					OK:    true,
					Stale: true,
					Note:  "预热期间检测到新导入凭证，已跳过旧续期回写",
				}
				m.record(accountID, res)
				return res
			}
			if cerr != nil && !errors.Is(cerr, ErrCookiesChanged) && !errors.Is(cerr, ErrAccountNotFound) {
				logging.Warning("keepalive", "保存账号 %s 页面预热 Cookie 失败: %v", accountID, cerr)
			} else if cerr == nil && len(committed) > 0 {
				changed = true
				for _, k := range committed {
					if !containsStr(updatedKeys, k) {
						updatedKeys = append(updatedKeys, k)
					}
				}
			}
		}
		if !warm.Alive {
			ok = false
			notes = append(notes, "页面重定向至登录页，会话已失效")
			if m.onSessionState != nil {
				m.onSessionState(accountID, true)
			}
		} else if warm.Status >= 200 && warm.Status < 400 {
			if !ok {
				ok = true
				switch {
				case skippedSeed:
					notes = append(notes, "页面会话探活正常")
				case !allowRotate:
					notes = append(notes, "页面会话保活正常")
				case rotateFailed:
					notes = append(notes, "RotateCookies 失败但页面会话仍存活")
				}
			}
		}
	}

	if ok {
		if m.commit != nil && !changed {
			// Refresh last_rotated_at safely without overwriting fresher cookies.
			if _, cerr := m.commit(accountID, current, map[string]string{}); cerr != nil && !errors.Is(cerr, ErrCookiesChanged) && !errors.Is(cerr, ErrAccountNotFound) {
				logging.Warning("keepalive", "刷新账号 %s last_rotated_at 失败: %v", accountID, cerr)
			}
		}
		if m.onRecovered != nil {
			m.onRecovered(accountID)
		}
	}

	if updatedKeys == nil {
		updatedKeys = []string{}
	}
	res := KeepaliveRefreshResult{
		OK:      ok,
		Status:  status,
		Changed: changed,
		Updated: updatedKeys,
		Note:    strings.Join(notes, "；"),
	}
	if !ok {
		if rotateErr != nil {
			res.Error = logging.RedactText(rotateErr.Error())
		} else if res.Note != "" {
			res.Error = res.Note
		} else {
			res.Error = "续期失败"
		}
	}
	m.record(accountID, res)
	logging.Info("keepalive", "Cookie 续期%s: account=%s reason=%s status=%d changed=%t %s",
		map[bool]string{true: "成功", false: "失败"}[ok], accountID, reason, status, changed, res.Note)
	return res
}

// RefreshAll refreshes all enabled accounts (or onlyIDs when specified),
// deduplicating accounts that share the same session anchor on scheduled runs.
func (m *KeepaliveManager) RefreshAll(ctx context.Context, reason string, onlyIDs []string, force bool) KeepaliveBatchResult {
	if m == nil || m.store == nil {
		return KeepaliveBatchResult{OK: false, Error: "服务未初始化", Results: map[string]KeepaliveRefreshResult{}}
	}
	start := time.Now()
	m.mu.Lock()
	if m.running && time.Since(m.runningSince) < keepaliveStaleTakeover {
		m.mu.Unlock()
		return KeepaliveBatchResult{OK: false, Error: "上一轮续期还在进行中，请稍等", Results: map[string]KeepaliveRefreshResult{}}
	}
	if m.running {
		logging.Warning("keepalive", "上一轮 Cookie 续期疑似卡住，强制接管")
	}
	m.running = true
	m.runningSince = start
	m.mu.Unlock()

	results := map[string]KeepaliveRefreshResult{}
	attempted := 0
	defer func() {
		okN, skipN, failN, chgN := 0, 0, 0, 0
		for _, r := range results {
			switch {
			case r.Skipped:
				skipN++
			case r.OK:
				okN++
			default:
				failN++
			}
			if r.Changed {
				chgN++
			}
		}
		durMs := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0
		now := time.Now()
		shouldPublish := reason != "keepalive" || attempted > 0
		m.mu.Lock()
		if shouldPublish {
			m.okCount, m.skippedCount, m.failedCount, m.changedCount = okN, skipN, failN, chgN
			m.lastRun = float64(now.UnixMilli()) / 1000.0
			m.lastRunText = formatKeepaliveTime(now)
			m.lastDurationMs = durMs
			m.hasLastRun = true
		}
		m.running = false
		m.runningSince = time.Time{}
		m.mu.Unlock()
		if shouldPublish {
			logging.Info("keepalive", "Cookie 批量续期完成(%s): 成功=%d, 跳过=%d, 失败=%d, 变更=%d, 耗时=%.1fms",
				reason, okN, skipN, failN, chgN, durMs)
		}
	}()

	onlySet := map[string]bool{}
	for _, id := range onlyIDs {
		if id != "" {
			onlySet[id] = true
		}
	}
	seenAnchors := map[string]string{}
	cfg := config.CookieKeepalive()
	minAge := time.Duration(cfg.IntervalMinutes) * time.Minute

	for _, listed := range m.store.List() {
		if ctx.Err() != nil {
			break
		}
		if len(onlySet) > 0 {
			if !onlySet[listed.ID] {
				continue
			}
		} else if !listed.Enabled {
			continue
		}
		meta, ok := m.store.Get(listed.ID)
		if !ok {
			continue
		}
		if meta.VerificationRequired && !force {
			results[meta.ID] = KeepaliveRefreshResult{Skipped: true, Note: "账号需要身份验证，已跳过"}
			continue
		}
		if reason == "keepalive" && !force && meta.LastRotatedAt != nil && *meta.LastRotatedAt > 0 {
			last := time.Unix(int64(*meta.LastRotatedAt), 0)
			if time.Since(last) < minAge {
				results[meta.ID] = KeepaliveRefreshResult{Skipped: true, Status: http.StatusOK, Note: "距离上次续期未达间隔，已跳过"}
				continue
			}
		}
		if cookies, err := m.store.LoadCookies(meta.ID); err == nil && len(cookies) > 0 {
			if anchor := SessionAnchor(cookies); anchor != "" {
				if firstID, exists := seenAnchors[anchor]; exists && !force {
					results[meta.ID] = KeepaliveRefreshResult{
						OK:      true,
						Skipped: true,
						Status:  http.StatusOK,
						Note:    fmt.Sprintf("与账号 %s 共享同一会话，已合并续期", firstID),
					}
					continue
				}
				seenAnchors[anchor] = meta.ID
			}
		}
		attempted++
		results[meta.ID] = m.RefreshAccount(ctx, meta.ID, reason, force)
		if !sleepContext(ctx, keepalivePerAccountPause) {
			break
		}
	}

	okN, skipN, failN, chgN := 0, 0, 0, 0
	for _, r := range results {
		switch {
		case r.Skipped:
			skipN++
		case r.OK:
			okN++
		default:
			failN++
		}
		if r.Changed {
			chgN++
		}
	}
	return KeepaliveBatchResult{
		OK:           !(failN > 0 && okN == 0),
		OkCount:      okN,
		SkippedCount: skipN,
		FailedCount:  failN,
		ChangedCount: chgN,
		Results:      results,
		Summary:      formatKeepaliveTime(time.Now()),
	}
}

// RunLoop executes automatic cookie keepalive cycles according to
// config.CookieKeepalive() and wakes immediately on NotifyConfigChanged().
func (m *KeepaliveManager) RunLoop(ctx context.Context) {
	if m == nil {
		return
	}
	cfg := config.CookieKeepalive()
	if cfg.Enabled {
		logging.Info("keepalive", "Cookie 自动保活已启动: 间隔=%d 分钟, 允许直连RotateCookies=%t",
			cfg.IntervalMinutes, cfg.AllowDirectRotate)
	} else {
		logging.Info("keepalive", "Cookie 自动保活当前已关闭")
	}
	// Initial gentle wait before first background tick so startup traffic settles.
	if !m.waitNext(ctx, 45*time.Second) {
		return
	}
	for {
		cfg = config.CookieKeepalive()
		if !cfg.Enabled {
			if !m.waitNext(ctx, 2*time.Minute) {
				return
			}
			continue
		}
		m.RefreshAll(ctx, "keepalive", nil, false)
		wait := time.Duration(cfg.IntervalMinutes) * time.Minute
		if wait > 5*time.Minute {
			// Check periodically so newly added or stale accounts are picked up smoothly.
			wait = 1 * time.Minute
		}
		if !m.waitNext(ctx, wait) {
			return
		}
	}
}

func (m *KeepaliveManager) waitNext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-m.wake:
		return ctx.Err() == nil
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
