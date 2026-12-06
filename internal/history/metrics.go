package history

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"sort"
	"strings"
	"time"
)

// metricsGroup aggregates one dimension slice of finished requests.
type metricsGroup struct {
	requests      int
	success       int
	rateLimited   int
	errors        int
	attempts      int
	retried       int
	promptTokens  int
	completionTok int
	totalTokens   int
	reasoningTok  int
	cachedTokens  int
	results       map[string]int
	finishReasons map[string]int
	latency       []float64
	firstByte     []float64
	lastUsed      float64
}

func newMetricsGroup() *metricsGroup {
	return &metricsGroup{results: map[string]int{}, finishReasons: map[string]int{}}
}

type metricsRow struct {
	model      string
	accountID  string
	keyID      string
	result     string
	startedAt  float64
	attempts   any
	finish     any
	elapsed    any
	firstByte  any
	prompt     any
	completion any
	total      any
	reasoning  any
	cached     any
}

func number(v any) float64 {
	switch x := v.(type) {
	case float64:
		if !math.IsInf(x, 0) && !math.IsNaN(x) {
			return x
		}
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		if f, err := x.Float64(); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f
		}
	}
	return 0
}

func sortedPercentile(values []float64, fraction float64) any {
	if len(values) == 0 {
		return nil
	}
	index := float64(len(values)-1) * fraction
	lower := int(math.Floor(index))
	upper := int(math.Ceil(index))
	value := values[lower] + (values[upper]-values[lower])*(index-float64(lower))
	return math.Round(value*100) / 100
}

func (g *metricsGroup) export() map[string]any {
	sort.Float64s(g.latency)
	sort.Float64s(g.firstByte)
	var successRate, retryRate any
	if g.requests > 0 {
		successRate = math.Round(float64(g.success)/float64(g.requests)*10000) / 100
		retryRate = math.Round(float64(g.retried)/float64(g.requests)*10000) / 100
	}
	var lastUsed any
	if g.lastUsed > 0 {
		lastUsed = time.Unix(int64(g.lastUsed), 0).UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"requests": g.requests, "success": g.success, "rate_limited": g.rateLimited,
		"errors": g.errors, "attempts": g.attempts, "retried": g.retried,
		"success_rate": successRate, "retry_rate": retryRate,
		"latency_p50_ms":    sortedPercentile(g.latency, 0.5),
		"latency_p95_ms":    sortedPercentile(g.latency, 0.95),
		"first_byte_p50_ms": sortedPercentile(g.firstByte, 0.5),
		"first_byte_p95_ms": sortedPercentile(g.firstByte, 0.95),
		"prompt_tokens":     g.promptTokens, "completion_tokens": g.completionTok,
		"total_tokens": g.totalTokens, "reasoning_tokens": g.reasoningTok,
		"cached_tokens": g.cachedTokens, "results": g.results,
		"finish_reasons": g.finishReasons, "last_used": lastUsed,
	}
}

func addToGroup(row metricsRow, g *metricsGroup) {
	result := row.result
	if result == "" {
		result = "error"
	}
	success := result == "success"
	rateLimited := result == "rate_limited"
	error_ := !success && !rateLimited
	attempts := int(number(row.attempts))
	if attempts == 0 {
		attempts = 1
	}
	finish := ""
	if s, ok := row.finish.(string); ok {
		finish = s
	}
	prompt := number(row.prompt)
	completion := number(row.completion)
	total := int(number(row.total))
	if total == 0 {
		total = int(prompt + completion)
	}
	latency := any(nil)
	if row.elapsed != nil {
		latency = row.elapsed
	}
	firstByte := any(nil)
	if row.firstByte != nil {
		firstByte = row.firstByte
	}
	g.requests++
	if success {
		g.success++
	}
	if rateLimited {
		g.rateLimited++
	}
	if error_ {
		g.errors++
	}
	g.attempts += attempts
	if attempts > 1 {
		g.retried++
	}
	g.results[result]++
	if finish != "" {
		g.finishReasons[finish]++
	}
	g.promptTokens += int(prompt)
	g.completionTok += int(completion)
	g.totalTokens += total
	g.reasoningTok += int(number(row.reasoning))
	g.cachedTokens += int(number(row.cached))
	if latency != nil {
		g.latency = append(g.latency, number(latency))
	}
	if firstByte != nil {
		g.firstByte = append(g.firstByte, number(firstByte))
	}
	if row.startedAt > g.lastUsed {
		g.lastUsed = row.startedAt
	}
}

// Metrics aggregates final client outcomes and latency distributions over a
// time window (basis: final client outcome, independent of retry penalties).
func (s *Store) Metrics(since, until float64, model, accountID string) (map[string]any, error) {
	return s.metrics(context.Background(), since, until, model, accountID)
}

func (s *Store) metrics(ctx context.Context, since, until float64, model, accountID string) (map[string]any, error) {
	s.mu.RLock()
	db := s.db
	days := s.days
	enabled := s.enabled
	activeCount := len(s.active)
	s.mu.RUnlock()
	if db == nil {
		out := emptyMetrics(since, until)
		out["history_days"] = days
		out["history_enabled"] = enabled
		out["active"] = activeCount
		return out, nil
	}
	clauses := []string{"started_at >= ?", "started_at <= ?", "result != 'running'"}
	params := []any{since, until}
	if model != "" {
		clean := strings.TrimPrefix(model, "models/")
		clauses = append(clauses, "(model = ? OR model = ?)")
		params = append(params, clean, "models/"+clean)
	}
	if accountID != "" {
		clauses = append(clauses, "account_id = ?")
		params = append(params, accountID)
	}
	query := `SELECT model, account_id, key_id, result, started_at,
		CASE WHEN json_valid(payload) THEN json_extract(payload, '$.elapsed_ms') END,
		CASE WHEN json_valid(payload) THEN json_extract(payload, '$.first_byte_ms') END,
		CASE WHEN json_valid(payload) THEN json_extract(payload, '$.account_name') END,
		CASE WHEN json_valid(payload) THEN json_extract(payload, '$.usage.prompt_tokens') END,
		CASE WHEN json_valid(payload) THEN json_extract(payload, '$.usage.completion_tokens') END,
		CASE WHEN json_valid(payload) THEN json_extract(payload, '$.usage.total_tokens') END,
		CASE WHEN json_valid(payload) THEN COALESCE(
			json_extract(payload, '$.usage.completion_tokens_details.reasoning_tokens'),
			json_extract(payload, '$.usage.reasoning_tokens')
		) END,
		CASE WHEN json_valid(payload) THEN json_extract(payload, '$.usage.cached_tokens') END,
		CASE WHEN json_valid(payload) THEN json_extract(payload, '$.finish_reason') END,
		CASE WHEN json_valid(payload) THEN json_array_length(payload, '$.attempts') END
		FROM requests WHERE ` + strings.Join(clauses, " AND ")
	rows, err := db.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	totals := newMetricsGroup()
	models := map[string]*metricsGroup{}
	accounts := map[string]*metricsGroup{}
	keys := map[string]*metricsGroup{}
	modelAccounts := map[string]map[string]*metricsGroup{}
	names := map[string]string{}
	interval := int64(3600)
	if until-since > 2*86400 {
		interval = 86400
	}
	series := map[int64]*metricsGroup{}

	for rows.Next() {
		var row metricsRow
		var accountName any
		if err := rows.Scan(&row.model, &row.accountID, &row.keyID, &row.result, &row.startedAt,
			&row.elapsed, &row.firstByte, &accountName, &row.prompt, &row.completion,
			&row.total, &row.reasoning, &row.cached, &row.finish, &row.attempts); err != nil {
			continue
		}
		modelKey := row.model
		if modelKey == "" {
			modelKey = "未识别模型"
		}
		modelKey = strings.TrimPrefix(modelKey, "models/")
		accountKey := row.accountID
		if accountKey == "" {
			accountKey = "未调度"
		}
		keyKey := row.keyID
		if keyKey == "" {
			keyKey = "匿名"
		}
		if name, ok := accountName.(string); ok && name != "" {
			names[accountKey] = name
		} else if _, seen := names[accountKey]; !seen {
			names[accountKey] = accountKey
		}
		bucket := int64(math.Floor(row.startedAt/float64(interval))) * interval
		groups := []*metricsGroup{totals, groupAt(models, modelKey), groupAt(accounts, accountKey), groupAt(keys, keyKey), groupAt(series, bucket)}
		if _, ok := modelAccounts[modelKey]; !ok {
			modelAccounts[modelKey] = map[string]*metricsGroup{}
		}
		groups = append(groups, groupAt(modelAccounts[modelKey], accountKey))
		row.model = modelKey
		for _, g := range groups {
			addToGroup(row, g)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Include empty buckets so idle periods remain visible, bounded to avoid OOM on extreme ranges.
	const maxEmptyBuckets = 5000
	startBucket := int64(math.Floor(since/float64(interval))) * interval
	endBucket := int64(math.Floor(until/float64(interval))) * interval
	if startBucket <= endBucket && (endBucket-startBucket)/interval <= maxEmptyBuckets {
		for bucket := startBucket; bucket <= endBucket; bucket += interval {
			if _, ok := series[bucket]; !ok {
				series[bucket] = newMetricsGroup()
			}
		}
	}

	modelsOut := map[string]any{}
	for key, value := range models {
		accountsOut := make([]any, 0, len(modelAccounts[key]))
		for account, metrics := range modelAccounts[key] {
			accountsOut = append(accountsOut, mergeAccountEntry(account, names[account], metrics))
		}
		modelsOut[key] = mergeWith(map[string]any{}, value.export(), map[string]any{"accounts": accountsOut})
	}
	accountsOut2 := map[string]any{}
	for key, value := range accounts {
		accountsOut2[key] = mergeWith(value.export(), map[string]any{"name": names[key]}, nil)
	}
	keysOut := map[string]any{}
	for key, value := range keys {
		keysOut[key] = value.export()
	}
	seriesList := make([]any, 0, len(series))
	for _, bucket := range sortedBuckets(series) {
		seriesList = append(seriesList, mergeWith(map[string]any{"timestamp": bucket}, series[bucket].export(), nil))
	}
	return map[string]any{
		"totals":           totals.export(),
		"models":           modelsOut,
		"accounts":         accountsOut2,
		"keys":             keysOut,
		"series":           seriesList,
		"since":            since,
		"until":            until,
		"interval_seconds": interval,
		"history_days":     days,
		"history_enabled":  enabled,
		"active":           activeCount,
		"basis":            "final_client_outcome",
	}, nil
}

func mergeAccountEntry(account, name string, metrics *metricsGroup) map[string]any {
	return mergeWith(map[string]any{"account_id": account, "name": name}, metrics.export(), nil)
}

func mergeWith(base, overlay map[string]any, extra map[string]any) map[string]any {
	for k, v := range overlay {
		base[k] = v
	}
	for k, v := range extra {
		base[k] = v
	}
	return base
}

func groupAt[V comparable](m map[V]*metricsGroup, key V) *metricsGroup {
	if g, ok := m[key]; ok {
		return g
	}
	g := newMetricsGroup()
	m[key] = g
	return g
}

func sortedBuckets(m map[int64]*metricsGroup) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func emptyMetrics(since, until float64) map[string]any {
	return map[string]any{
		"totals": newMetricsGroup().export(), "models": map[string]any{},
		"accounts": map[string]any{}, "keys": map[string]any{}, "series": []any{},
		"since": since, "until": until, "interval_seconds": 3600,
		"history_days": 0, "history_enabled": false, "active": 0,
		"basis": "final_client_outcome",
	}
}

// DashboardMetrics serves the dashboard's moving windows with a short cache.
// Callers receive a shallow top-level clone so per-request mutations never race
// against cached entries.
func (s *Store) DashboardMetrics(since, until float64, lookbackHours int, model, accountID string) (map[string]any, error) {
	return s.DashboardMetricsContext(context.Background(), since, until, lookbackHours, model, accountID)
}

// DashboardMetricsContext stops reading and aggregating when the request is cancelled.
func (s *Store) DashboardMetricsContext(ctx context.Context, since, until float64, lookbackHours int, model, accountID string) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if math.IsNaN(since) || math.IsInf(since, 0) || math.IsNaN(until) || math.IsInf(until, 0) {
		return nil, ErrBadRange
	}
	now := float64(time.Now().UnixMilli()) / 1000
	start := since
	if start == 0 {
		start = now - float64(lookbackHours)*3600
	}
	end := until
	if end == 0 || end > now {
		end = now
	}
	if start > end {
		return nil, ErrBadRange
	}
	cutoff := now - float64(s.days)*86400
	if end < cutoff {
		// Valid historical range entirely outside retention window: return empty metrics cleanly.
		s.mu.RLock()
		out := emptyMetrics(start, end)
		out["history_days"] = s.days
		out["history_enabled"] = s.enabled
		out["active"] = len(s.active)
		s.mu.RUnlock()
		return out, nil
	}
	if start < cutoff {
		start = cutoff
	}
	s.mu.RLock()
	revision := s.metricsRev
	activeCount := len(s.active)
	key := metricsCacheKey{since: since, until: until, lookbackHours: lookbackHours, model: model, accountID: accountID}
	if cached, ok := s.metricsCache[key]; ok && cached.revision == revision && time.Now().Before(cached.expires) {
		cloned := maps.Clone(cached.value)
		cloned["active"] = activeCount
		s.mu.RUnlock()
		return cloned, nil
	}
	s.mu.RUnlock()

	result, err := s.metrics(ctx, start, end, model, accountID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.metricsCache[key] = metricsCacheEntry{revision: revision, expires: time.Now().Add(15 * time.Second), value: result}
	if len(s.metricsCache) > 16 {
		for k := range s.metricsCache {
			delete(s.metricsCache, k)
			break
		}
	}
	s.mu.Unlock()
	return maps.Clone(result), nil
}

// ErrBadRange indicates that the requested metrics window is invalid.
var ErrBadRange = errors.New("开始时间不能晚于结束时间")
