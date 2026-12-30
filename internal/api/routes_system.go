package api

import (
	"cmp"
	"math"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/application"
	"aistudioapi/internal/memorybudget"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/transport"
)

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireJSONMethod(w, r, http.MethodGet) {
		return
	}
	collector := s.Stats
	stats := collector.Snapshot()
	var allAccounts []accounts.Meta
	if s.Store != nil {
		allAccounts = s.Store.List()
	}
	rotation := s.Rotator.ReportAccounts(allAccounts)
	type modelReport struct {
		AccountBreakdown []statsRow `json:"account_breakdown"`
		application.ModelStatsItem
	}
	models := make(map[string]modelReport, len(stats))
	var total struct {
		CachedTokens     int `json:"cached_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		Errors           int `json:"errors"`
		PromptTokens     int `json:"prompt_tokens"`
		RateLimited      int `json:"rate_limited"`
		ReasoningTokens  int `json:"reasoning_tokens"`
		Requests         int `json:"requests"`
		Success          int `json:"success"`
		TotalTokens      int `json:"total_tokens"`
	}
	for name, value := range stats {
		total.CachedTokens += value.CachedTokens
		total.CompletionTokens += value.CompletionTokens
		total.Errors += value.Errors
		total.PromptTokens += value.PromptTokens
		total.RateLimited += value.RateLimited
		total.ReasoningTokens += value.ReasoningTokens
		total.Requests += value.Requests
		total.Success += value.Success
		total.TotalTokens += value.TotalTokens
		key := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "models/")
		models[name] = modelReport{
			AccountBreakdown: statsRows(allAccounts, rotation, key, true),
			ModelStatsItem:   value,
		}
	}
	// A missing collector historically returns {}, not nine zero counters.
	var totals any = struct{}{}
	if collector != nil {
		totals = total
	}
	s.writeReportJSON(w, r, map[string]any{
		"models": models, "totals": totals,
		"accounts": statsRows(allAccounts, rotation, "", false),
		"enabled":  true, "mode": rotation.Strategy, "rotation": rotation.Accounts,
		"upstream_keepalive": transport.H2PingStatus(),
	})
}

// Both views have the same JSON shape. Keep rows contiguous instead of
// allocating and sorting a 17-key map for every account × model pair.
type statsRow struct {
	AccountID            string  `json:"account_id"`
	AuthUser             string  `json:"auth_user"`
	Quota                int     `json:"configured_quota"`
	Cooldown             int     `json:"cooldown_remaining"`
	Email                *string `json:"email"`
	Enabled              bool    `json:"enabled"`
	Group                string  `json:"group"`
	Available            bool    `json:"is_available"`
	Name                 string  `json:"name"`
	UsedPercent          float64 `json:"quota_used_percent"`
	Tier                 string  `json:"tier"`
	RateLimited          int     `json:"today_rate_limited"`
	Reasoning            int     `json:"today_reasoning_tokens"`
	Requests             int     `json:"today_requests"`
	Success              int     `json:"today_success"`
	Tokens               int     `json:"today_tokens"`
	VerificationRequired bool    `json:"verification_required"`
}

func statsRows(all []accounts.Meta, rotation *rotator.AccountReport, model string, perModel bool) []statsRow {
	rows := make([]statsRow, len(all))
	for i := range all {
		m := &all[i]
		row := statsRow{
			AccountID: m.ID, Name: m.Name, AuthUser: m.AuthUser, Email: m.Email, Tier: m.Tier, Group: m.Group,
			Enabled: m.Enabled, VerificationRequired: m.VerificationRequired,
		}
		if perModel {
			daily := rotation.DailyUsage(m, model)
			row.Available = daily.Available
			row.Quota = daily.Quota
			row.Requests = daily.Requests
			row.Success = daily.Success
			row.RateLimited = daily.RateLimited
			row.Tokens = daily.TotalTokens
			row.Reasoning = daily.ReasoningTokens
			row.Cooldown = daily.Cooldown
			row.UsedPercent = daily.UsedPercent
		} else {
			status := rotation.Accounts[m.ID]
			row.Quota = rotation.Quota(m.Tier, model)
			row.Requests = status.TodayTotalRequests
			row.Success = status.TodayTotalSuccess
			row.RateLimited = status.TodayTotalRateLimited
			row.Tokens = status.TodayTotalTokens
			row.Reasoning = status.TodayTotalReasoningTokens
			row.Cooldown = status.CooldownRemaining
			row.Available = m.Enabled && !m.VerificationRequired && !status.SessionExpired && row.Cooldown == 0
			if row.Quota > 0 {
				row.UsedPercent = math.Min(100, math.Round(float64(row.Requests)*1000/float64(row.Quota))/10)
			}
		}
		rows[i] = row
	}
	return rows
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	default:
		return 0
	}
}

func (s *Server) handleMemory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireJSONMethod(w, r, http.MethodGet) {
		return
	}
	var rssMB, peakMB any
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for line := range strings.SplitSeq(string(data), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				if fields := strings.Fields(line); len(fields) >= 2 {
					if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
						rssMB = kb / 1024
					}
				}
			}
			if strings.HasPrefix(line, "VmHWM:") {
				if fields := strings.Fields(line); len(fields) >= 2 {
					if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
						peakMB = kb / 1024
					}
				}
			}
		}
	}
	cg := memorybudget.DetectCgroup()
	var cgroupCurrent, cgroupLimit any
	if cg.HasCur {
		cgroupCurrent = cg.CurrentMB
	}
	if cg.HasLimit {
		cgroupLimit = cg.LimitMB
	}
	// Report the same cgroup sample as cgroup_limit_mb, even if limits change.
	budgetMB := cmp.Or(memorybudget.OverrideMB(), cg.LimitMB)
	if budgetMB == 0 && s.Settings != nil {
		budgetMB = s.Settings.InflightMemoryBytes / (1024 * 1024)
	}
	s.writeJSON(w, 200, map[string]any{
		"pid": os.Getpid(), "rss_mb": rssMB, "rss_peak_mb": peakMB, "children": []any{},
		"cgroup_current_mb": cgroupCurrent, "cgroup_limit_mb": cgroupLimit,
		"budget_mb":                  budgetMB,
		"malloc_arena_max":           os.Getenv("MALLOC_ARENA_MAX"),
		"inflight_memory_bytes":      s.Memory.Limit(),
		"inflight_memory_used_bytes": s.Memory.Used(),
		"inflight_memory_rejections": s.Memory.Rejections(),
		"goroutines":                 runtime.NumGoroutine(),
	})
}

func (s *Server) handleRotation(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/rotation")
	path = strings.TrimPrefix(path, "/")
	if s.Rotator == nil {
		s.writeJSON(w, 503, map[string]any{"enabled": false, "message": "调度器未初始化"})
		return
	}
	if path == "" {
		if !s.requireJSONMethod(w, r, http.MethodGet) {
			return
		}
		report := s.Rotator.ReportAccounts(nil)
		s.writeJSON(w, 200, map[string]any{"enabled": true, "mode": report.Strategy, "accounts": report.Accounts, "upstream_keepalive": transport.H2PingStatus()})
		return
	}
	switch path {
	case "summary":
		if !s.requireJSONMethod(w, r, http.MethodGet) {
			return
		}
		s.writeJSON(w, 200, map[string]any{"enabled": true, "mode": s.Rotator.Strategy(), "accounts": s.Rotator.HealthSummary(nil), "upstream_keepalive": transport.H2PingStatus()})
	case "clear-cooldown":
		if !s.requireJSONMethod(w, r, http.MethodPost) {
			return
		}
		var body struct {
			AccountID string `json:"account_id"`
			Model     string `json:"model"`
		}
		if err := decodeBody(r, &body); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
			return
		}
		touched := s.Rotator.ClearCooldown(body.AccountID, body.Model)
		s.writeJSON(w, 200, map[string]any{"ok": true, "cleared": touched, "accounts": s.Rotator.AllStats()})
	case "clear-unsupported":
		if !s.requireJSONMethod(w, r, http.MethodPost) {
			return
		}
		var body struct {
			AccountID string `json:"account_id"`
			Model     string `json:"model"`
		}
		if err := decodeBody(r, &body); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
			return
		}
		cleared := s.Rotator.ClearModelUnsupported(body.AccountID, body.Model)
		s.writeJSON(w, 200, map[string]any{"ok": true, "cleared": cleared, "accounts": s.Rotator.AllStats()})
	case "cleanup-ghosts":
		if !s.requireJSONMethod(w, r, http.MethodPost) {
			return
		}
		count, ids := s.Rotator.CleanupGhosts()
		s.writeJSON(w, 200, map[string]any{"ok": true, "cleaned_count": count, "cleaned_ids": ids, "accounts": s.Rotator.AllStats()})
	case "accounts":
		if !s.requireJSONMethod(w, r, http.MethodGet) {
			return
		}
		s.writeJSON(w, 200, s.Rotator.AllStats())
	case "next":
		if !s.requireJSONMethod(w, r, http.MethodPost) {
			return
		}
		if s.Store == nil {
			s.writeJSON(w, 503, map[string]any{"detail": "账号存储未初始化"})
			return
		}
		currentID := s.Store.ActiveID()
		// Exclude currentID so sticky bonus does not re-pick the same account.
		next := s.Rotator.GetNextAccount("", currentID, currentID, nil, nil, false)
		if next == nil || !s.Rotator.IsAccountAvailable(next.ID, "") {
			s.writeJSON(w, 404, map[string]any{"detail": "没有可用的账号"})
			return
		}
		meta, err := s.activateAccount(next.ID)
		if err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": "切换失败"})
			return
		}
		s.writeJSON(w, 200, map[string]any{"ok": true, "account": map[string]any{"id": meta.ID, "name": meta.Name, "email": meta.Email}})
	default:
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
	}
}
