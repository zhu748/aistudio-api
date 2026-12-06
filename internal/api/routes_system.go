package api

import (
	"math"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/memorybudget"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/transport"
)

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	report := map[string]any{"models": map[string]any{}, "totals": map[string]any{}}
	if s.Stats != nil {
		report = s.Stats.Report()
	}
	rotStats := map[string]map[string]any{}
	mode := "sticky"
	if s.Rotator != nil {
		rotStats = s.Rotator.AllStats()
		mode = s.Rotator.Strategy()
	}
	var allAccounts []accounts.Meta
	if s.Store != nil {
		allAccounts = s.Store.List()
	}
	accountsBreakdown := make([]map[string]any, 0, len(allAccounts))
	for _, m := range allAccounts {
		todayReqs, todaySuccess, todayRL, todayTokens, todayReasoning := 0, 0, 0, 0, 0
		isAvail := m.Enabled && !m.VerificationRequired
		cooldownRem := 0
		if rs, ok := rotStats[m.ID]; ok && rs != nil {
			if expired, _ := rs["session_expired"].(bool); expired {
				isAvail = false
			}
			todayReqs = intFromAny(rs["today_total_requests"])
			todaySuccess = intFromAny(rs["today_total_success"])
			todayRL = intFromAny(rs["today_total_rate_limited"])
			todayTokens = intFromAny(rs["today_total_tokens"])
			todayReasoning = intFromAny(rs["today_total_reasoning_tokens"])
			cooldownRem = intFromAny(rs["cooldown_remaining"])
		}
		quota := rotator.ResolveTierQuota(m.Tier, "")
		usedPct := 0.0
		if quota > 0 {
			usedPct = math.Min(100.0, math.Round(float64(todayReqs)*1000.0/float64(quota))/10.0)
		}
		var email any
		if m.Email != nil {
			email = *m.Email
		}
		accountsBreakdown = append(accountsBreakdown, map[string]any{
			"account_id":             m.ID,
			"name":                   m.Name,
			"auth_user":              m.AuthUser,
			"email":                  email,
			"tier":                   m.Tier,
			"group":                  m.Group,
			"enabled":                m.Enabled,
			"verification_required":  m.VerificationRequired,
			"today_requests":         todayReqs,
			"today_success":          todaySuccess,
			"today_rate_limited":     todayRL,
			"today_tokens":           todayTokens,
			"today_reasoning_tokens": todayReasoning,
			"configured_quota":       quota,
			"quota_used_percent":     usedPct,
			"is_available":           isAvail && cooldownRem == 0,
			"cooldown_remaining":     cooldownRem,
		})
	}
	// Populate per-model account_breakdown inside report["models"][modelName].
	if modelsRaw, ok := report["models"].(map[string]any); ok {
		for modelName, mv := range modelsRaw {
			modelMap, ok := mv.(map[string]any)
			if !ok {
				continue
			}
			normModel := strings.TrimPrefix(modelName, "models/")
			breakdown := make([]map[string]any, 0, len(allAccounts))
			for _, m := range allAccounts {
				var todayReqs, todaySuccess, todayRL, todayTokens, todayReasoning, cooldownRem int
				isAvail := m.Enabled && !m.VerificationRequired
				if rs, ok := rotStats[m.ID]; ok && rs != nil {
					if expired, _ := rs["session_expired"].(bool); expired {
						isAvail = false
					}
					if tm, ok := rs["today_models"].(map[string]any); ok {
						if dm, ok := tm[normModel].(map[string]any); ok {
							todayReqs = intFromAny(dm["requests"])
							todaySuccess = intFromAny(dm["success"])
							todayRL = intFromAny(dm["rate_limited"])
							todayTokens = intFromAny(dm["total_tokens"])
							todayReasoning = intFromAny(dm["reasoning_tokens"])
							cooldownRem = intFromAny(dm["cooldown_remaining"])
						}
					}
				}
				quota := rotator.ResolveTierQuota(m.Tier, normModel)
				usedPct := 0.0
				if quota > 0 {
					usedPct = math.Min(100.0, math.Round(float64(todayReqs)*1000.0/float64(quota))/10.0)
				}
				var email any
				if m.Email != nil {
					email = *m.Email
				}
				breakdown = append(breakdown, map[string]any{
					"account_id":             m.ID,
					"name":                   m.Name,
					"auth_user":              m.AuthUser,
					"email":                  email,
					"tier":                   m.Tier,
					"group":                  m.Group,
					"enabled":                m.Enabled,
					"verification_required":  m.VerificationRequired,
					"today_requests":         todayReqs,
					"today_success":          todaySuccess,
					"today_rate_limited":     todayRL,
					"today_tokens":           todayTokens,
					"today_reasoning_tokens": todayReasoning,
					"configured_quota":       quota,
					"quota_used_percent":     usedPct,
					"is_available":           isAvail && cooldownRem == 0,
					"cooldown_remaining":     cooldownRem,
				})
			}
			modelMap["account_breakdown"] = breakdown
		}
	}
	report["accounts"] = accountsBreakdown
	report["enabled"] = true
	report["mode"] = mode
	report["rotation"] = rotStats
	report["upstream_keepalive"] = transport.H2PingStatus()
	s.writeJSON(w, 200, report)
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
	if r.Method != http.MethodGet {
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	var rssMB, peakMB any
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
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
	budgetMB := memorybudget.DetectMB()
	if budgetMB == 0 && s.Settings != nil {
		budgetMB = s.Settings.InflightMemoryBytes / (1024 * 1024)
	}
	var inflightLimit, inflightUsed int
	var inflightRejects int64
	if s.Memory != nil {
		inflightLimit = s.Memory.Limit()
		inflightUsed = s.Memory.Used()
		inflightRejects = int64(s.Memory.Rejections())
	}
	s.writeJSON(w, 200, map[string]any{
		"pid": os.Getpid(), "rss_mb": rssMB, "rss_peak_mb": peakMB, "children": []any{},
		"cgroup_current_mb": cgroupCurrent, "cgroup_limit_mb": cgroupLimit,
		"budget_mb":                  budgetMB,
		"malloc_arena_max":           os.Getenv("MALLOC_ARENA_MAX"),
		"inflight_memory_bytes":      inflightLimit,
		"inflight_memory_used_bytes": inflightUsed, "inflight_memory_rejections": inflightRejects,
		"goroutines": runtime.NumGoroutine(),
	})
}

func (s *Server) handleRotation(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/rotation")
	path = strings.TrimPrefix(path, "/")
	if s.Rotator == nil {
		s.writeJSON(w, 503, map[string]any{"enabled": false, "message": "调度器未初始化"})
		return
	}
	mode := s.Rotator.Strategy()
	if path == "" {
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.writeJSON(w, 200, map[string]any{"enabled": true, "mode": mode, "accounts": s.Rotator.AllStats(), "upstream_keepalive": transport.H2PingStatus()})
		return
	}
	switch path {
	case "summary":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.writeJSON(w, 200, map[string]any{"enabled": true, "mode": mode, "accounts": s.Rotator.HealthSummary(), "upstream_keepalive": transport.H2PingStatus()})
	case "clear-cooldown":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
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
	case "cleanup-ghosts":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		count, ids := s.Rotator.CleanupGhosts()
		s.writeJSON(w, 200, map[string]any{"ok": true, "cleaned_count": count, "cleaned_ids": ids, "accounts": s.Rotator.AllStats()})
	case "accounts":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.writeJSON(w, 200, map[string]any{"enabled": true, "mode": mode, "accounts": s.Rotator.AllStats()})
	case "next":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		if s.Store == nil {
			s.writeJSON(w, 503, map[string]any{"detail": "账号存储未初始化"})
			return
		}
		currentID := s.Store.ActiveID()
		// Exclude currentID so sticky bonus does not re-pick the same account.
		next := s.Rotator.GetNextAccount("", currentID, currentID, nil, nil, false)
		if next == nil {
			s.writeJSON(w, 404, map[string]any{"detail": "没有可用的账号"})
			return
		}
		meta, err := s.activateAccount(next.ID)
		if err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": "切换失败"})
			return
		}
		s.Rotator.ClearCooldown(next.ID, "")
		s.writeJSON(w, 200, map[string]any{"ok": true, "account": map[string]any{"id": meta.ID, "name": meta.Name, "email": meta.Email}})
	default:
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
	}
}
