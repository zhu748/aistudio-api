package history

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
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
	latency       metricSamples
	firstByte     metricSamples
	parts         []*metricsGroup
	lastUsed      float64
}

func newMetricsGroup() *metricsGroup {
	return &metricsGroup{results: map[string]int{}, finishReasons: map[string]int{}}
}

// Keep full blocks instead of copying every prior sample as a window grows.
// Only one contiguous workspace is needed to sort each exact distribution.
type metricSamples [][]float64

func (s metricSamples) append(value float64) metricSamples {
	n := len(s)
	if n == 0 || len(s[n-1]) == cap(s[n-1]) {
		// Start with two samples, then double total capacity up to 8 KiB blocks.
		size := 1 << min(max(n, 1), 10)
		s = append(s, make([]float64, 0, size))
		n++
	}
	s[n-1] = append(s[n-1], value)
	return s
}

type metricsScan struct {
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

type metricsSample struct {
	result, finish                string
	attempts                      int
	prompt, completion, total     int
	reasoning, cached             int
	elapsed, firstByte, startedAt float64
	hasElapsed, hasFirstByte      bool
}

func metricNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if !math.IsInf(x, 0) && !math.IsNaN(x) {
			return x, true
		}
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		if f, err := x.Float64(); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f, true
		}
	}
	return 0, false
}

func number(v any) float64 {
	n, _ := metricNumber(v)
	return n
}

// roundMetric rounds the underlying float to two decimal places, as Python
// round(value, 2) does. Scaling before rounding can create a false halfway
// case (for example 2.675 -> 267.5).
func roundMetric(v float64) float64 {
	var buf [32]byte
	out, _ := strconv.ParseFloat(string(strconv.AppendFloat(buf[:0], v, 'f', 2, 64)), 64)
	return out
}

func sortedPercentile(values []float64, fraction float64) any {
	if len(values) == 0 {
		return nil
	}
	index := float64(len(values)-1) * fraction
	lower := int(math.Floor(index))
	upper := int(math.Ceil(index))
	lo, hi := values[lower], values[upper]
	weight := index - float64(lower)
	span := hi - lo
	if math.IsInf(span, 0) {
		// Opposite-sign legacy samples can be finite while their difference
		// isn't. Avoid producing an unencodable infinity in the whole report.
		return roundMetric(lo*(1-weight) + hi*weight)
	}
	return roundMetric(lo + span*weight)
}

// MetricRow keeps the fixed fields of a dashboard group in their former
// JSON key order. Only the four dimension-specific fields are optional.
// Model rows always have at least one account; unnamed accounts use a
// nonempty fallback. A zero timestamp is a real bucket, not an absent one.
type MetricRow struct {
	AccountID        string         `json:"account_id,omitempty"`
	Accounts         []MetricRow    `json:"accounts,omitempty"`
	Attempts         int            `json:"attempts"`
	CachedTokens     int            `json:"cached_tokens"`
	CompletionTokens int            `json:"completion_tokens"`
	Errors           int            `json:"errors"`
	FinishReasons    map[string]int `json:"finish_reasons"`
	FirstByteP50     any            `json:"first_byte_p50_ms"`
	FirstByteP95     any            `json:"first_byte_p95_ms"`
	LastUsed         any            `json:"last_used"`
	LatencyP50       any            `json:"latency_p50_ms"`
	LatencyP95       any            `json:"latency_p95_ms"`
	Name             string         `json:"name,omitempty"`
	PromptTokens     int            `json:"prompt_tokens"`
	RateLimited      int            `json:"rate_limited"`
	ReasoningTokens  int            `json:"reasoning_tokens"`
	Requests         int            `json:"requests"`
	Results          map[string]int `json:"results"`
	Retried          int            `json:"retried"`
	RetryRate        any            `json:"retry_rate"`
	Success          int            `json:"success"`
	SuccessRate      any            `json:"success_rate"`
	Timestamp        *int64         `json:"timestamp,omitempty"`
	TotalTokens      int            `json:"total_tokens"`
}

// MetricsReport is a dashboard snapshot. Cached readers share its immutable
// breakdowns but get a private copy with the current active count.
type MetricsReport struct {
	Accounts        map[string]*MetricRow `json:"accounts"`
	Active          int                   `json:"active"`
	Basis           string                `json:"basis"`
	HistoryDays     int                   `json:"history_days"`
	HistoryEnabled  bool                  `json:"history_enabled"`
	IntervalSeconds int64                 `json:"interval_seconds"`
	Keys            map[string]*MetricRow `json:"keys"`
	Models          map[string]*MetricRow `json:"models"`
	Series          []MetricRow           `json:"series"`
	Since           float64               `json:"since"`
	Totals          MetricRow             `json:"totals"`
	Until           float64               `json:"until"`
}

func (r MetricsReport) withActive(active int) *MetricsReport {
	r.Active = active
	return &r
}

// The model/account pairs partition each model, each account and the total.
// Sort their actual samples (not their percentiles) in a shared workspace.
// Only scalar results escape; latency and first byte can reuse the same space.
func (g *metricsGroup) export(scratch []float64) MetricRow {
	percentiles := func(values func(*metricsGroup) metricSamples) (any, any) {
		samples := scratch[:0]
		parts := g.parts
		if len(parts) == 0 {
			parts = []*metricsGroup{g}
		}
		for _, part := range parts {
			for _, block := range values(part) {
				samples = append(samples, block...)
			}
		}
		sort.Float64s(samples)
		return sortedPercentile(samples, 0.5), sortedPercentile(samples, 0.95)
	}
	p50, p95 := percentiles(func(part *metricsGroup) metricSamples { return part.latency })
	first50, first95 := percentiles(func(part *metricsGroup) metricSamples { return part.firstByte })
	var successRate, retryRate any
	if g.requests > 0 {
		successRate = roundMetric(float64(g.success) / float64(g.requests) * 100)
		retryRate = roundMetric(float64(g.retried) / float64(g.requests) * 100)
	}
	var lastUsed any
	if g.lastUsed > 0 {
		seconds, frac := math.Modf(g.lastUsed)
		stamp := time.Unix(int64(seconds), int64(math.RoundToEven(frac*1e6))*1000).UTC()
		layout := "2006-01-02T15:04:05-07:00"
		if stamp.Nanosecond() != 0 {
			layout = "2006-01-02T15:04:05.000000-07:00"
		}
		lastUsed = stamp.Format(layout)
	}
	return MetricRow{
		Requests: g.requests, Success: g.success, RateLimited: g.rateLimited,
		Errors: g.errors, Attempts: g.attempts, Retried: g.retried,
		SuccessRate: successRate, RetryRate: retryRate,
		LatencyP50: p50, LatencyP95: p95, FirstByteP50: first50, FirstByteP95: first95,
		PromptTokens: g.promptTokens, CompletionTokens: g.completionTok,
		TotalTokens: g.totalTokens, ReasoningTokens: g.reasoningTok, CachedTokens: g.cachedTokens,
		Results: g.results, FinishReasons: g.finishReasons, LastUsed: lastUsed,
	}
}

func (row metricsScan) sample() metricsSample {
	finish, _ := row.finish.(string)
	prompt := number(row.prompt)
	completion := number(row.completion)
	sample := metricsSample{
		result: row.result, finish: finish, startedAt: row.startedAt,
		attempts: int(number(row.attempts)), prompt: int(prompt), completion: int(completion),
		total: int(number(row.total)), reasoning: int(number(row.reasoning)), cached: int(number(row.cached)),
	}
	// Invalid legacy samples still count as requests, not zero-ms events.
	sample.elapsed, sample.hasElapsed = metricNumber(row.elapsed)
	sample.firstByte, sample.hasFirstByte = metricNumber(row.firstByte)
	if sample.result == "" {
		sample.result = "error"
	}
	if sample.total == 0 {
		sample.total = int(prompt + completion)
	}
	return sample
}

func (g *metricsGroup) add(sample metricsSample) {
	g.requests++
	switch sample.result {
	case "success":
		g.success++
	case "rate_limited":
		g.rateLimited++
	default:
		g.errors++
	}
	g.attempts += sample.attempts
	if sample.attempts > 1 {
		g.retried++
	}
	g.results[sample.result]++
	if sample.finish != "" {
		g.finishReasons[sample.finish]++
	}
	g.promptTokens += sample.prompt
	g.completionTok += sample.completion
	g.totalTokens += sample.total
	g.reasoningTok += sample.reasoning
	g.cachedTokens += sample.cached
	if len(g.parts) == 0 {
		if sample.hasElapsed {
			g.latency = g.latency.append(sample.elapsed)
		}
		if sample.hasFirstByte {
			g.firstByte = g.firstByte.append(sample.firstByte)
		}
	}
	if sample.startedAt > g.lastUsed {
		g.lastUsed = sample.startedAt
	}
}

// Metrics aggregates final client outcomes and latency distributions over a
// time window (basis: final client outcome, independent of retry penalties).
func (s *Store) Metrics(since, until float64, model, accountID string) (*MetricsReport, error) {
	return s.metrics(context.Background(), since, until, model, accountID)
}

func (s *Store) metrics(ctx context.Context, since, until float64, model, accountID string) (*MetricsReport, error) {
	if s.metricsGate != nil {
		select {
		case s.metricsGate <- struct{}{}:
			defer func() { <-s.metricsGate }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	db := s.db
	days := s.days
	enabled := s.enabled
	activeCount := len(s.active)
	s.mu.RUnlock()
	if db == nil {
		out := emptyMetrics(since, until)
		out.HistoryDays = days
		out.HistoryEnabled = enabled
		out.Active = activeCount
		return out, nil
	}
	// A detached producer can finish before delivery. Ignore both legacy
	// result markers and separate pending receipts, even on producer errors.
	// IS NOT includes ordinary rows whose delivery_state is SQL NULL.
	clauses := []string{"started_at >= ?", "started_at <= ?", "result NOT IN ('running', 'awaiting_delivery')",
		"json_extract(payload, '$.delivery_state') IS NOT 'awaiting_delivery'"}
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
		json_extract(payload, '$.elapsed_ms'),
		json_extract(payload, '$.first_byte_ms'),
		json_extract(payload, '$.account_name'),
		json_extract(payload, '$.prompt_tokens'),
		json_extract(payload, '$.completion_tokens'),
		json_extract(payload, '$.total_tokens'),
		json_extract(payload, '$.reasoning_tokens'),
		json_extract(payload, '$.cached_tokens'),
		json_extract(payload, '$.finish_reason'),
		json_extract(payload, '$.attempt_count')` + finishedSource + " WHERE " + strings.Join(clauses, " AND ")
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
	accountOrder := map[string][]string{}
	type accountLabel struct {
		name string
		at   float64
	}
	labels := map[string]accountLabel{}
	interval := int64(3600)
	if until-since > 2*86400 {
		interval = 86400
	}
	series := map[int64]*metricsGroup{}

	// Scan overwrites all fields, including NULL scalars. Reuse the destinations
	// instead of allocating a new escaping row for every SQLite result.
	var row metricsScan
	var latency, firstByte int
	var accountName any
	for rows.Next() {
		if err := rows.Scan(&row.model, &row.accountID, &row.keyID, &row.result, &row.startedAt,
			&row.elapsed, &row.firstByte, &accountName, &row.prompt, &row.completion,
			&row.total, &row.reasoning, &row.cached, &row.finish, &row.attempts); err != nil {
			return nil, err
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
			previous := labels[accountKey]
			if previous.name == "" || row.startedAt > previous.at || (row.startedAt == previous.at && name < previous.name) {
				labels[accountKey] = accountLabel{name, row.startedAt}
			}
		}
		bucket := int64(math.Floor(row.startedAt/float64(interval))) * interval
		perAccount := modelAccounts[modelKey]
		if perAccount == nil {
			perAccount = map[string]*metricsGroup{}
			modelAccounts[modelKey] = perAccount
		}
		modelGroup, accountGroup := groupAt(models, modelKey), groupAt(accounts, accountKey)
		pair := groupAt(perAccount, accountKey)
		if pair.requests == 0 {
			accountOrder[modelKey] = append(accountOrder[modelKey], accountKey)
			modelGroup.parts = append(modelGroup.parts, pair)
			accountGroup.parts = append(accountGroup.parts, pair)
			totals.parts = append(totals.parts, pair)
		}
		groups := [...]*metricsGroup{totals, modelGroup, accountGroup, groupAt(keys, keyKey), groupAt(series, bucket), pair}
		sample := row.sample()
		if sample.hasElapsed {
			latency++
		}
		if sample.hasFirstByte {
			firstByte++
		}
		for _, g := range groups {
			g.add(sample)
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

	nameFor := func(account string) string {
		if label, ok := labels[account]; ok {
			return label.name
		}
		return account
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scratch := make([]float64, 0, max(latency, firstByte))
	totalsOut := totals.export(scratch)
	export := func(g *metricsGroup) MetricRow {
		// Each group is a subset of this window. If the counts agree, the
		// samples are identical: don't copy and sort the whole window again.
		if g.requests != totals.requests {
			return g.export(scratch)
		}
		entry := totalsOut
		entry.Results, entry.FinishReasons = g.results, g.finishReasons
		return entry
	}
	modelsOut := make(map[string]*MetricRow, len(models))
	for key, value := range models {
		pairsOut := make([]MetricRow, 0, len(modelAccounts[key]))
		for _, account := range accountOrder[key] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			entry := export(modelAccounts[key][account])
			entry.AccountID = account
			entry.Name = nameFor(account)
			pairsOut = append(pairsOut, entry)
		}
		entry := export(value)
		entry.Accounts = pairsOut
		modelsOut[key] = &entry
	}
	accountsOut := make(map[string]*MetricRow, len(accounts))
	for key, value := range accounts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := export(value)
		entry.Name = nameFor(key)
		accountsOut[key] = &entry
	}
	keysOut := make(map[string]*MetricRow, len(keys))
	for key, value := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		keysOut[key] = new(export(value))
	}
	seriesList := make([]MetricRow, 0, len(series))
	for _, bucket := range sortedBuckets(series) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := export(series[bucket])
		entry.Timestamp = &bucket
		seriesList = append(seriesList, entry)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &MetricsReport{
		Totals: totalsOut, Models: modelsOut, Accounts: accountsOut, Keys: keysOut, Series: seriesList,
		Since: since, Until: until, IntervalSeconds: interval, HistoryDays: days,
		HistoryEnabled: enabled, Active: activeCount, Basis: "final_client_outcome",
	}, nil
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

func emptyMetrics(since, until float64) *MetricsReport {
	return &MetricsReport{
		Totals: newMetricsGroup().export(nil), Models: map[string]*MetricRow{}, Accounts: map[string]*MetricRow{},
		Keys: map[string]*MetricRow{}, Series: []MetricRow{}, Since: since, Until: until,
		IntervalSeconds: 3600, Basis: "final_client_outcome",
	}
}

// DashboardMetrics serves the dashboard's moving windows with a short cache.
// Callers receive a shallow top-level clone so per-request mutations never race
// against cached entries.
func (s *Store) DashboardMetrics(since, until float64, lookbackHours int, model, accountID string) (*MetricsReport, error) {
	return s.DashboardMetricsContext(context.Background(), since, until, lookbackHours, model, accountID)
}

// DashboardMetricsContext stops reading and aggregating when the request is cancelled.
func (s *Store) DashboardMetricsContext(ctx context.Context, since, until float64, lookbackHours int, model, accountID string) (*MetricsReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if math.IsNaN(since) || math.IsInf(since, 0) || math.IsNaN(until) || math.IsInf(until, 0) {
		return nil, ErrBadRange
	}
	key := metricsCacheKey{since: since, until: until, lookbackHours: lookbackHours, model: model, accountID: accountID}
	waited := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		// Resolve moving bounds together with the revision. A reader queued
		// behind an older scan must not cache its old end time after a write.
		now := float64(time.Now().UnixMilli()) / 1000
		start, end := since, until
		if start == 0 {
			start = now - float64(lookbackHours)*3600
		}
		if end == 0 || end > now {
			end = now
		}
		if start > end {
			s.mu.Unlock()
			return nil, ErrBadRange
		}
		cutoff := now - float64(s.days)*86400
		if end < cutoff {
			active := len(s.active)
			s.mu.Unlock()
			out := emptyMetrics(start, end)
			out.HistoryDays = s.days
			out.HistoryEnabled = s.enabled
			out.Active = active
			return out, nil
		}
		if cached, ok := s.metricsCache[key]; ok && time.Now().Before(cached.expires) {
			active := len(s.active)
			s.mu.Unlock()
			return cached.value.withActive(active), nil
		}
		flight := s.metricsPending[key]
		if flight == nil {
			flight = &metricsFlight{revision: s.metricsRev, done: make(chan struct{})}
			s.metricsPending[key] = flight
			s.mu.Unlock()
			return s.loadDashboard(ctx, key, flight, max(start, cutoff), end)
		}
		// One scan per window, even across writes. Only join a snapshot
		// current on arrival or started later. Subsequent writes invalidate
		// the cache, not the read already shared by these callers.
		join := waited || flight.revision == s.metricsRev
		s.mu.Unlock()
		select {
		case <-flight.done:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if join && flight.result != nil {
				s.mu.RLock()
				active := len(s.active)
				s.mu.RUnlock()
				return flight.result.withActive(active), nil
			}
			// An older scan completed or its leader disconnected. Compete
			// for the next one; don't reserve a worker for a cancelled caller.
			waited = true
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *Store) loadDashboard(ctx context.Context, key metricsCacheKey, flight *metricsFlight, start, end float64) (*MetricsReport, error) {
	result, err := s.metrics(ctx, start, end, key.model, key.accountID)
	s.mu.Lock()
	defer s.mu.Unlock()
	defer close(flight.done)
	if s.metricsPending[key] == flight {
		delete(s.metricsPending, key)
		if err == nil {
			flight.result = result
		}
	}
	if err != nil {
		return nil, err
	}
	result.Active = len(s.active)
	if s.metricsRev == flight.revision {
		s.metricsCache[key] = metricsCacheEntry{expires: time.Now().Add(15 * time.Second), value: result}
		if len(s.metricsCache) > 16 {
			for k := range s.metricsCache {
				delete(s.metricsCache, k)
				break
			}
		}
	}
	return new(*result), nil
}

// ErrBadRange indicates that the requested metrics window is invalid.
var ErrBadRange = errors.New("开始时间不能晚于结束时间")
