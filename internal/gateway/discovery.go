package gateway

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/modeldefs"
	"aistudioapi/internal/transport"
)

// Discovery caches the upstream ListModels catalog.
type Discovery struct {
	mu                  sync.RWMutex
	client              *Client
	models              []map[string]any
	byID                map[string]map[string]any
	byAlias             map[string]map[string]any
	quotaFamilies       map[string]string
	quotaMembers        map[string][]string
	fetchedAt           time.Time
	lastRefreshAttempt  time.Time
	ttl                 time.Duration
	minRefreshInterval  time.Duration
	isFallback          bool
	lastFetchFailed     bool
	allowShrink         bool
	generation          int
	stop                context.CancelFunc
	stopped             chan struct{}
	refreshing          chan struct{}
	lastError           error
	rejectedThinking    map[string]map[int]time.Time
	rejectedThinkingTTL time.Duration
}

var extraModels = []map[string]any{
	{"id": "gemini-helium", "displayName": "Gemini Helium", "description": "Gemini Helium flagship reasoning model"},
	{"id": "gemini-4-hydrogen", "displayName": "Gemini Hydrogen", "description": "Gemini 4 Hydrogen flagship reasoning model"},
	{"id": "gemini-4-neon", "displayName": "Gemini Neon", "description": "Gemini 4 Neon flagship reasoning model"},
	{"id": "gemini-4-carbon", "displayName": "Gemini Carbon", "description": "Gemini 4 Carbon flagship reasoning model"},
}

// NewDiscovery creates a model discovery service.
func NewDiscovery(client *Client) *Discovery {
	d := &Discovery{
		client:              client,
		ttl:                 600 * time.Second,
		minRefreshInterval:  60 * time.Second,
		byID:                map[string]map[string]any{},
		byAlias:             map[string]map[string]any{},
		quotaFamilies:       map[string]string{},
		quotaMembers:        map[string][]string{},
		refreshing:          make(chan struct{}, 1),
		rejectedThinking:    map[string]map[int]time.Time{},
		rejectedThinkingTTL: 6 * time.Hour,
	}
	d.loadStatic()
	return d
}

func cloneModelMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

func translateDisplayThinkingLevelsToWire(models []map[string]any) {
	// ListModels reports Extra High in display space as 5, while GenerateContent
	// wire expects 6 (origin/python 5453c0b5 & 4420744b). Only translate 5->6
	// when 6 is not already present so already-normalized snapshots and Live
	// lists such as [6,4,1,2,3] remain unchanged.
	for _, info := range models {
		if rawLevels, ok := info["thinkingLevels"]; ok && rawLevels != nil {
			levels := intSliceAny(rawLevels)
			has5, has6 := containsInt(levels, 5), containsInt(levels, 6)
			if has5 && !has6 {
				out := make([]int, len(levels))
				for i, n := range levels {
					if n == 5 {
						out[i] = 6
					} else {
						out[i] = n
					}
				}
				info["thinkingLevels"] = anyInts(out)
			}
		}
		if n, ok := asIntAny(info["defaultThinkingLevel"]); ok && n == 5 {
			info["defaultThinkingLevel"] = 6
		}
	}
}

func mergeExtraModels(models []map[string]any) []map[string]any {
	translateDisplayThinkingLevelsToWire(models)
	staticByID := map[string]map[string]any{}
	for _, sm := range modeldefs.StaticModels() {
		id := strings.ToLower(strings.TrimPrefix(stringValue(sm["id"]), "models/"))
		if id != "" && staticByID[id] == nil {
			staticByID[id] = sm
		}
	}
	present := make(map[string]bool, len(models)*2)
	for _, m := range models {
		if id := strings.ToLower(strings.TrimPrefix(stringValue(m["id"]), "models/")); id != "" {
			present[id] = true
		}
		for _, a := range stringSliceAny(m["aliases"]) {
			if alias := strings.ToLower(strings.TrimPrefix(a, "models/")); alias != "" {
				present[alias] = true
			}
		}
	}
	for _, extra := range extraModels {
		extraID := strings.ToLower(strings.TrimPrefix(stringValue(extra["id"]), "models/"))
		if !present[extraID] {
			if rich, ok := staticByID[extraID]; ok {
				models = append(models, cloneModelMap(rich))
			} else {
				models = append(models, cloneModelMap(extra))
			}
			present[extraID] = true
		}
	}
	return models
}

func (d *Discovery) loadStatic() {
	d.mu.Lock()
	defer d.mu.Unlock()
	var models []map[string]any
	for _, m := range modeldefs.StaticModels() {
		models = append(models, cloneModelMap(m))
	}
	d.models = mergeExtraModels(models)
	d.isFallback = true
	d.reindexLocked()
}

func stringSliceAny(v any) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, a := range list {
			if s, ok := a.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func rowAt(row []any, idx int) any {
	if idx < 0 || idx >= len(row) {
		return nil
	}
	return row[idx]
}

func (d *Discovery) reindexLocked() {
	d.byID = map[string]map[string]any{}
	d.byAlias = map[string]map[string]any{}
	for _, m := range d.models {
		id, _ := m["id"].(string)
		id = strings.TrimPrefix(strings.ToLower(id), "models/")
		if id != "" {
			d.byID[id] = m
		}
		for _, s := range stringSliceAny(m["aliases"]) {
			alias := strings.TrimPrefix(strings.ToLower(s), "models/")
			if alias != "" {
				d.byAlias[alias] = m
			}
		}
	}
}

// StartBackgroundRefresh starts the periodic refresh loop.
func (d *Discovery) StartBackgroundRefresh(ctx context.Context) {
	d.mu.Lock()
	if d.stopped != nil {
		d.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	d.stop, d.stopped = cancel, done
	d.mu.Unlock()
	go func() {
		defer func() {
			d.mu.Lock()
			d.stop, d.stopped = nil, nil
			close(done)
			d.mu.Unlock()
		}()
		defer cancel()
		d.Refresh(ctx)
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				d.Refresh(ctx)
			case <-ctx.Done():
				return
			}
		}
	}()
}

// StopBackgroundRefresh stops the refresh loop.
func (d *Discovery) StopBackgroundRefresh() {
	d.mu.Lock()
	stop, done := d.stop, d.stopped
	d.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
}

// InvalidateCache forces the next read to refetch and replace the catalog cleanly.
func (d *Discovery) InvalidateCache() {
	d.mu.Lock()
	d.fetchedAt = time.Time{}
	d.allowShrink = true
	d.generation++
	d.mu.Unlock()
}

// InvalidateCacheIfDegraded invalidates the cache only when the current catalog
// is still static fallback, empty, or the last refresh failed, avoiding repeated
// upstream ListModels calls on routine account rotation.
func (d *Discovery) InvalidateCacheIfDegraded() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.isFallback && !d.lastFetchFailed && len(d.models) > 0 {
		return false
	}
	if d.minRefreshInterval > 0 && !d.lastRefreshAttempt.IsZero() && time.Since(d.lastRefreshAttempt) < d.minRefreshInterval {
		return false
	}
	d.fetchedAt = time.Time{}
	d.generation++
	return true
}

func isPaidCatalogEntry(info map[string]any) bool {
	if paid, ok := info["paid"].(bool); ok && paid {
		return true
	}
	for _, n := range intSliceAny(info["accessModes"]) {
		if n == 3 || n == 4 {
			return true
		}
	}
	return false
}

func mergeMissingPaidModels(prev, next []map[string]any) []map[string]any {
	present := make(map[string]bool, len(next)*2)
	for _, m := range next {
		if id := strings.ToLower(strings.TrimPrefix(stringValue(m["id"]), "models/")); id != "" {
			present[id] = true
		}
		for _, a := range stringSliceAny(m["aliases"]) {
			if alias := strings.ToLower(strings.TrimPrefix(a, "models/")); alias != "" {
				present[alias] = true
			}
		}
	}
	for _, old := range prev {
		if !isPaidCatalogEntry(old) {
			continue
		}
		id := strings.ToLower(strings.TrimPrefix(stringValue(old["id"]), "models/"))
		if id == "" || present[id] {
			continue
		}
		next = append(next, cloneModelMap(old))
		present[id] = true
	}
	return next
}

// Refresh fetches the catalog if stale.
func (d *Discovery) Refresh(ctx context.Context) {
	select {
	case d.refreshing <- struct{}{}:
		defer func() { <-d.refreshing }()
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil {
		return
	}
	d.mu.RLock()
	fresh := !d.fetchedAt.IsZero() && time.Since(d.fetchedAt) < d.ttl
	throttled := !d.allowShrink && d.minRefreshInterval > 0 && !d.lastRefreshAttempt.IsZero() && time.Since(d.lastRefreshAttempt) < d.minRefreshInterval
	generation := d.generation
	allowShrink := d.allowShrink
	d.mu.RUnlock()
	if fresh || throttled {
		return
	}
	if d.client == nil {
		return
	}
	d.mu.Lock()
	d.lastRefreshAttempt = time.Now()
	d.mu.Unlock()
	body, err := d.client.ListModels(ctx)
	var models []map[string]any
	if err == nil {
		models = parseListModelResponse(body)
	}
	var quotaFamilies map[string]string
	var quotaMembers map[string][]string
	if qBody, qErr := d.client.ListQuotaModels(ctx); qErr == nil {
		quotaFamilies, quotaMembers = parseQuotaModelsResponse(qBody)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if generation != d.generation || ctx.Err() != nil {
		return
	}
	d.lastError = err
	if len(quotaFamilies) > 0 {
		d.quotaFamilies = quotaFamilies
		d.quotaMembers = quotaMembers
	}
	if len(models) == 0 {
		d.lastFetchFailed = true
		d.fetchedAt = time.Now().Add(-d.ttl + time.Minute)
		return
	}
	if !allowShrink && !d.isFallback && len(d.models) > 0 {
		models = mergeMissingPaidModels(d.models, models)
	}
	d.models = models
	d.isFallback = false
	d.lastFetchFailed = false
	d.allowShrink = false
	d.fetchedAt = time.Now()
	d.reindexLocked()
}

// RecordRejectedThinkingLevel passively records a thinking level rejected with
// HTTP 400 by upstream for the given model (6h TTL, zero extra upstream probes).
func (d *Discovery) RecordRejectedThinkingLevel(model string, level int) {
	if d == nil || level <= 0 {
		return
	}
	clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	if clean == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rejectedThinking == nil {
		d.rejectedThinking = map[string]map[int]time.Time{}
	}
	bucket := d.rejectedThinking[clean]
	if bucket == nil {
		bucket = map[int]time.Time{}
		d.rejectedThinking[clean] = bucket
	}
	bucket[level] = time.Now()
}

// RejectedThinkingLevels returns active (non-expired) passively rejected thinking levels for model.
func (d *Discovery) RejectedThinkingLevels(model string) map[int]bool {
	if d == nil {
		return nil
	}
	clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	if clean == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	bucket := d.rejectedThinking[clean]
	if len(bucket) == 0 {
		return nil
	}
	ttl := d.rejectedThinkingTTL
	if ttl <= 0 {
		ttl = 6 * time.Hour
	}
	now := time.Now()
	var out map[int]bool
	for lvl, ts := range bucket {
		if now.Sub(ts) > ttl {
			delete(bucket, lvl)
			continue
		}
		if out == nil {
			out = map[int]bool{}
		}
		out[lvl] = true
	}
	if len(bucket) == 0 {
		delete(d.rejectedThinking, clean)
	}
	return out
}

// ClearRejectedThinkingLevels clears passively rejected thinking levels for one model or all models.
func (d *Discovery) ClearRejectedThinkingLevels(model string) {
	if d == nil {
		return
	}
	clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	d.mu.Lock()
	defer d.mu.Unlock()
	if clean == "" {
		d.rejectedThinking = map[string]map[int]time.Time{}
		return
	}
	delete(d.rejectedThinking, clean)
}

// FilterThinkingLevels removes passively rejected levels (and Live's leading 6="off")
// from a model's declared wire thinking levels list.
func (d *Discovery) FilterThinkingLevels(model string, levels []int) []int {
	if len(levels) == 0 {
		return levels
	}
	liveLeadingOff := false
	idx6, idx3 := -1, -1
	for i, n := range levels {
		if n == 6 && idx6 < 0 {
			idx6 = i
		}
		if n == 3 && idx3 < 0 {
			idx3 = i
		}
	}
	if idx6 == 0 && idx3 > 0 {
		liveLeadingOff = true
	}
	rejected := d.RejectedThinkingLevels(model)
	out := make([]int, 0, len(levels))
	for i, n := range levels {
		if liveLeadingOff && i == 0 && n == 6 {
			continue
		}
		if rejected[n] {
			continue
		}
		out = append(out, n)
	}
	return out
}

var thinkingOrderRank = map[int]int{4: 0, 1: 1, 2: 2, 3: 3, 5: 4, 6: 5}

// SuggestFallbackThinkingLevel chooses the closest non-rejected supported level
// for a model after upstream rejected a thinking level with HTTP 400.
func (d *Discovery) SuggestFallbackThinkingLevel(model string, rejected int) (int, bool) {
	if d == nil {
		return 0, false
	}
	info := d.GetCachedModelInfo(model)
	var raw []int
	if info != nil {
		raw = intSliceAny(info["thinkingLevels"])
	}
	candidates := d.FilterThinkingLevels(model, raw)
	filtered := make([]int, 0, len(candidates))
	for _, n := range candidates {
		if n != rejected && n > 0 {
			filtered = append(filtered, n)
		}
	}
	if len(filtered) == 0 {
		return 0, false
	}
	targetRank, hasTarget := thinkingOrderRank[rejected]
	if !hasTarget {
		return filtered[len(filtered)-1], true
	}
	best := filtered[0]
	bestDist := 999
	bestRank := -1
	for _, n := range filtered {
		rank, ok := thinkingOrderRank[n]
		if !ok {
			continue
		}
		dist := rank - targetRank
		if dist < 0 {
			dist = -dist
		}
		// Tie-break toward lower level to avoid accidentally escalating latency/cost.
		if dist < bestDist || (dist == bestDist && rank < bestRank) {
			best = n
			bestDist = dist
			bestRank = rank
		}
	}
	return best, true
}

// QuotaFamilySiblings returns normalized model IDs sharing an upstream quota bucket with modelID.
func (d *Discovery) QuotaFamilySiblings(modelID string) []string {
	clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(modelID)), "models/")
	if clean == "" {
		return nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	family := d.quotaFamilies[clean]
	if family == "" {
		return []string{clean}
	}
	members := d.quotaMembers[family]
	if len(members) == 0 {
		return []string{clean}
	}
	return append([]string(nil), members...)
}

func parseQuotaModelsResponse(body []byte) (map[string]string, map[string][]string) {
	text := strings.TrimSpace(string(body))
	text = strings.TrimPrefix(text, ")]}'")
	text = strings.TrimLeft(text, " \t\r\n")
	var root []any
	if err := transport.DecodeJSON([]byte(text), &root); err != nil || len(root) == 0 {
		return nil, nil
	}
	families, _ := root[0].([]any)
	if len(families) == 0 {
		return nil, nil
	}
	familyMap := map[string]string{}
	var order []string
	for _, item := range families {
		entry, ok := item.([]any)
		if !ok || len(entry) == 0 {
			continue
		}
		familyID, ok := entry[0].(string)
		if !ok {
			continue
		}
		familyID = strings.ToLower(strings.TrimSpace(familyID))
		if familyID == "" {
			continue
		}
		rawInstances, _ := rowAt(entry, 4).([]any)
		for _, instRaw := range rawInstances {
			inst, ok := instRaw.([]any)
			if !ok || len(inst) == 0 {
				continue
			}
			rawID, ok := inst[0].(string)
			if !ok {
				continue
			}
			cleanID := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rawID)), "models/")
			if cleanID == "" {
				continue
			}
			if _, seen := familyMap[cleanID]; !seen {
				order = append(order, cleanID)
			}
			familyMap[cleanID] = familyID
		}
	}
	if len(familyMap) == 0 {
		return nil, nil
	}
	membersMap := map[string][]string{}
	for _, mid := range order {
		fid := familyMap[mid]
		membersMap[fid] = append(membersMap[fid], mid)
	}
	return familyMap, membersMap
}

func parseListModelResponse(body []byte) []map[string]any {
	text := strings.TrimSpace(string(body))
	text = strings.TrimPrefix(text, ")]}'")
	text = strings.TrimLeft(text, " \t\r\n")
	var root []any
	if err := transport.DecodeJSON([]byte(text), &root); err != nil {
		return nil
	}
	var out []map[string]any
	if len(root) == 0 {
		return nil
	}
	items, _ := root[0].([]any)
	for _, item := range items {
		row, ok := item.([]any)
		if !ok || len(row) == 0 {
			continue
		}
		info := parseModelRow(row)
		if info == nil {
			continue
		}
		out = append(out, info)
	}
	if len(out) == 0 {
		return nil
	}
	return mergeExtraModels(out)
}

func stringValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(jsonNumber(x)), "0"), ".")
	}
	return ""
}

func jsonNumber(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

func parseModelRow(row []any) map[string]any {
	if len(row) == 0 {
		return nil
	}
	id, ok := row[0].(string)
	if !ok || id == "" {
		return nil
	}
	id = strings.TrimPrefix(id, "models/")
	methods := stringListAt(row, 7)
	keep := false
	for _, m := range methods {
		if strings.Contains(m, "generateContent") {
			keep = true
			break
		}
	}
	lower := strings.ToLower(id)
	if !keep && !strings.Contains(lower, "image") && !strings.Contains(lower, "veo") && !strings.Contains(lower, "lyria") {
		return nil
	}
	info := map[string]any{"id": id, "name": "models/" + id}
	if v, ok := rowAt(row, 2).(string); ok {
		info["version"] = v
	}
	if v, ok := rowAt(row, 3).(string); ok {
		info["displayName"] = v
	}
	if v, ok := rowAt(row, 4).(string); ok {
		info["description"] = v
	}
	if v, ok := numberAt(row, 5); ok {
		info["inputTokenLimit"] = v
	}
	if v, ok := numberAt(row, 6); ok {
		info["outputTokenLimit"] = v
	}
	info["supportedGenerationMethods"] = methods
	if v, ok := numberAt(row, 8); ok {
		info["temperature"] = v
	}
	if v, ok := numberAt(row, 9); ok {
		info["topP"] = v
	}
	if v, ok := numberAt(row, 10); ok {
		info["topK"] = v
	}
	if aliases, ok := rowAt(row, 56).([]any); ok {
		var list []string
		for _, a := range aliases {
			if s, ok := a.(string); ok && s != "" {
				list = append(list, strings.TrimPrefix(s, "models/"))
			} else if pair, ok := a.([]any); ok && len(pair) > 0 {
				if s, ok := pair[0].(string); ok && s != "" {
					list = append(list, strings.TrimPrefix(s, "models/"))
				}
			}
		}
		info["aliases"] = list
	}
	caps := intListAt(row, 64)
	info["capabilities"] = capabilityNames(caps)
	info["capabilityCodes"] = anyInts(caps)
	if thinkingRaw, ok := rowAt(row, 71).([]any); ok {
		if len(thinkingRaw) > 5 {
			if n, ok := asIntAny(thinkingRaw[5]); ok {
				info["defaultThinkingLevel"] = n
			}
		}
		if len(thinkingRaw) > 6 {
			if levels, ok := thinkingRaw[6].([]any); ok {
				ints := make([]int, 0, len(levels))
				seen := map[int]bool{}
				for _, x := range levels {
					if n, ok := asIntAny(x); ok {
						if !seen[n] {
							seen[n] = true
							ints = append(ints, n)
						}
					}
				}
				info["thinkingLevels"] = anyInts(ints)
			}
		}
	}
	paid := false
	if rawPaid := rowAt(row, 77); rawPaid != nil {
		if v, ok := rawPaid.(bool); ok {
			paid = v
		} else if n, ok := asIntAny(rawPaid); ok {
			info["paidCode"] = n
			paid = n == 2
		}
	}
	info["paid"] = paid
	// row[82] is the primary accessModes gate ([1,3]=Pro+, [1,4]=Ultra-only).
	// row[87] can be populated on free models (e.g. gemini-3.1-flash-lite has
	// paid=nil, row[82]=nil, row[87]=[1,3]), so keep it separate instead of
	// falling back into accessModes and falsely blocking free accounts.
	access := intListAt(row, 82)
	info["accessModes"] = anyInts(access)
	if altAccess := intListAt(row, 87); len(altAccess) > 0 {
		info["altAccessModes"] = anyInts(altAccess)
	}
	if v, ok := numberAt(row, 83); ok {
		if n, ok2 := asIntAny(v); ok2 {
			info["unknownFlag13"] = n
		}
	}
	if rowAt(row, 85) != nil {
		info["unknownFlag45"] = 1
	}
	if rawFlag95 := rowAt(row, 95); rawFlag95 != nil {
		if b, ok := rawFlag95.(bool); ok {
			if b {
				info["restrictedPaidFlag"] = 1
			}
		} else if n, ok := asIntAny(rawFlag95); ok {
			if n != 0 {
				info["restrictedPaidFlag"] = n
			}
		} else {
			info["restrictedPaidFlag"] = 1
		}
	}
	info["is_image_model"] = containsInt(caps, 21) || strings.Contains(lower, "image") || strings.Contains(lower, "imagen")
	info["is_video_model"] = containsInt(caps, 20) || strings.Contains(lower, "veo")
	info["is_audio_model"] = containsInt(caps, 37) || containsInt(caps, 53) || strings.Contains(lower, "lyria") || strings.Contains(lower, "tts")
	info["category"] = modelCategory(id, caps)
	return info
}

func modelCategory(id string, caps []int) string {
	lower := strings.ToLower(id)
	switch {
	case containsInt(caps, 21) || strings.Contains(lower, "image") || strings.Contains(lower, "imagen"):
		return "image"
	case containsInt(caps, 20) || strings.Contains(lower, "veo"):
		return "video"
	case containsInt(caps, 37) || containsInt(caps, 53) || strings.Contains(lower, "lyria") || strings.Contains(lower, "tts"):
		return "audio"
	case strings.Contains(lower, "lite") || strings.Contains(lower, "8b") || strings.Contains(lower, "flash"):
		return "flash"
	case strings.Contains(lower, "gemma"):
		return "gemma"
	default:
		return "flagship"
	}
}

var capabilityNamesMap = map[int]string{
	1: "chat_model", 9: "code_execution", 10: "function_declarations", 12: "google_search",
	13: "url_context", 20: "video_route", 21: "image_route", 25: "thinking",
	26: "live_route", 35: "thinking_budget", 37: "speech_route", 43: "media_resolution",
	46: "speech_translation", 47: "aspect_ratio", 48: "code_assistant", 49: "output_resolution",
	52: "thinking_level", 53: "music_route", 54: "image_search", 58: "google_maps",
	59: "interaction_route", 85: "speech_metadata", 91: "output_continuation",
}

func capabilityNames(codes []int) []string {
	var out []string
	for _, c := range codes {
		if name, ok := capabilityNamesMap[c]; ok {
			out = append(out, name)
		}
	}
	return out
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func anyInts(list []int) []any {
	out := make([]any, 0, len(list))
	for _, n := range list {
		out = append(out, n)
	}
	return out
}

func numberAt(row []any, idx int) (any, bool) {
	if idx >= len(row) {
		return nil, false
	}
	switch v := row[idx].(type) {
	case json.Number:
		return v, true
	case float64:
		return v, true
	case int:
		return v, true
	case string:
		return v, true
	}
	return nil, false
}

func asIntAny(v any) (int, bool) {
	if v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	case float64:
		return int(n), true
	case int:
		return n, true
	}
	return 0, false
}

func stringListAt(row []any, idx int) []string {
	if idx >= len(row) {
		return nil
	}
	list, ok := row[idx].([]any)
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

func intListAt(row []any, idx int) []int {
	if idx >= len(row) {
		return nil
	}
	list, ok := row[idx].([]any)
	if !ok {
		return nil
	}
	out := make([]int, 0, len(list))
	for _, x := range list {
		if n, ok := asIntAny(x); ok {
			out = append(out, n)
		}
	}
	return out
}

// Models returns defensive copies of the cached catalog.
func (d *Discovery) Models() []map[string]any {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]map[string]any, 0, len(d.models))
	for _, m := range d.models {
		out = append(out, cloneModelMap(m))
	}
	return out
}

// GetCachedModelInfo returns metadata for a model id or alias.
func (d *Discovery) GetCachedModelInfo(model string) map[string]any {
	name := modeldefs.NormalizeModelName(model)
	d.mu.RLock()
	defer d.mu.RUnlock()
	return cloneModelMap(d.cachedModelLocked(name))
}

// The caller must copy or project the row before releasing the read lock.
func (d *Discovery) cachedModelLocked(name string) map[string]any {
	if m, ok := d.byID[name]; ok {
		return m
	}
	return d.byAlias[name]
}

func iterPaidModelRules(raw any) []map[string]any {
	if raw == nil {
		return nil
	}
	var out []map[string]any
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
	case map[string]any:
		defaultTiersForKey := func(key string) []string {
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "ultra_required", "ultra":
				return []string{"Ultra", "Ultra_20X"}
			case "pro_required", "pro":
				return []string{"Pro", "Ultra", "Ultra_20X"}
			default:
				return nil
			}
		}
		appendMapRule := func(key string, m map[string]any) {
			if len(stringSliceAny(m["required_tiers"])) == 0 {
				if def := defaultTiersForKey(key); len(def) > 0 {
					cp := cloneModelMap(m)
					cp["required_tiers"] = def
					out = append(out, cp)
					return
				}
			}
			out = append(out, m)
		}
		priority := []string{"ultra_required", "pro_required"}
		seen := make(map[string]bool, len(priority))
		for _, key := range priority {
			seen[key] = true
			if m, ok := v[key].(map[string]any); ok {
				appendMapRule(key, m)
			}
		}
		var extras []string
		for k := range v {
			if !seen[k] {
				extras = append(extras, k)
			}
		}
		sort.Strings(extras)
		for _, k := range extras {
			if m, ok := v[k].(map[string]any); ok {
				appendMapRule(k, m)
			}
		}
	}
	return out
}

func intSliceAny(v any) []int {
	switch list := v.(type) {
	case []int:
		return list
	case []any:
		out := make([]int, 0, len(list))
		for _, item := range list {
			if n, ok := asIntAny(item); ok {
				out = append(out, n)
			}
		}
		return out
	}
	return nil
}

// IsPaidModel reports whether the model requires a paid tier.
func (d *Discovery) IsPaidModel(model string) bool {
	info := d.GetCachedModelInfo(model)
	if info != nil {
		if paid, ok := info["paid"].(bool); ok && paid {
			return true
		}
		for _, n := range intSliceAny(info["accessModes"]) {
			if n == 3 || n == 4 {
				return true
			}
		}
		if containsInt(intSliceAny(info["capabilityCodes"]), 20) {
			return true
		}
		for _, c := range stringSliceAny(info["capabilities"]) {
			if c == "video_route" {
				return true
			}
		}
		if paid, ok := info["paid"].(bool); ok && !paid {
			return false
		}
	}
	doc := config.Get()
	for _, m := range iterPaidModelRules(doc["paid_model_rules"]) {
		if matchRule(m, model) {
			if paid, ok := m["paid"].(bool); ok {
				return paid
			}
			return true
		}
	}
	return false
}

func matchRule(rule map[string]any, model string) bool {
	name := strings.ToLower(modeldefs.NormalizeModelName(model))
	if v, ok := rule["model"].(string); ok && strings.EqualFold(v, model) {
		return true
	}
	if v, ok := rule["pattern"].(string); ok && strings.TrimSpace(v) != "" {
		pat := strings.ToLower(modeldefs.NormalizeModelName(strings.TrimSpace(v)))
		if strings.HasSuffix(pat, "*") {
			if strings.HasPrefix(name, strings.TrimSuffix(pat, "*")) {
				return true
			}
		} else if name == pat {
			return true
		}
	}
	if v, ok := rule["prefix"].(string); ok && v != "" && strings.HasPrefix(name, strings.ToLower(v)) {
		return true
	}
	for _, s := range stringSliceAny(rule["prefixes"]) {
		if s != "" && strings.HasPrefix(name, strings.ToLower(s)) {
			return true
		}
	}
	if v, ok := rule["contains"].(string); ok && v != "" && strings.Contains(name, strings.ToLower(v)) {
		return true
	}
	for _, s := range stringSliceAny(rule["contains"]) {
		if s != "" && strings.Contains(name, strings.ToLower(s)) {
			return true
		}
	}
	for _, s := range stringSliceAny(rule["exact"]) {
		if s != "" && name == strings.ToLower(modeldefs.NormalizeModelName(s)) {
			return true
		}
	}
	for _, s := range stringSliceAny(rule["models"]) {
		if s != "" && (strings.EqualFold(s, model) || name == strings.ToLower(modeldefs.NormalizeModelName(s))) {
			return true
		}
	}
	return false
}

func modelBlocksTrial(info map[string]any) bool {
	if info == nil {
		return false
	}
	if b, ok := info["restrictedPaidFlag"].(bool); ok {
		return b
	}
	if n, ok := asIntAny(info["restrictedPaidFlag"]); ok {
		return n != 0
	}
	return false
}

// GetRequiredTiers returns the tiers allowed to use a model.
func (d *Discovery) GetRequiredTiers(model string) []string {
	info := d.GetCachedModelInfo(model)
	blocksTrial := modelBlocksTrial(info)
	if info != nil {
		if access := intSliceAny(info["accessModes"]); len(access) > 0 {
			has3, has4 := false, false
			for _, n := range access {
				if n == 3 {
					has3 = true
				}
				if n == 4 {
					has4 = true
				}
			}
			if has4 && !has3 {
				return []string{"Ultra", "Ultra_20X"}
			}
			if has3 {
				if blocksTrial {
					return []string{"Pro", "Ultra", "Ultra_20X"}
				}
				return []string{"Pro_Trial", "Pro", "Ultra", "Ultra_20X"}
			}
		} else if paid, ok := info["paid"].(bool); ok && !paid {
			return nil
		}
	}
	doc := config.Get()
	for _, m := range iterPaidModelRules(doc["paid_model_rules"]) {
		if !matchRule(m, model) {
			continue
		}
		if paid, ok := m["paid"].(bool); ok && !paid {
			return nil
		}
		if tiers := stringSliceAny(m["required_tiers"]); len(tiers) > 0 {
			return tiers
		}
	}
	if d.IsPaidModel(model) {
		if blocksTrial {
			return []string{"Pro", "Ultra", "Ultra_20X"}
		}
		return []string{"Pro_Trial", "Pro", "Ultra", "Ultra_20X"}
	}
	return nil
}

// IsModelAllowedForTier reports whether a tier may use a model.
func (d *Discovery) IsModelAllowedForTier(model, tier string) bool {
	required := d.GetRequiredTiers(model)
	if len(required) == 0 {
		return true
	}
	for _, t := range required {
		if strings.EqualFold(t, tier) {
			return true
		}
	}
	return false
}

// Snapshot only the public fields under the read lock. Formatting and
// method filtering happen after release, just like the raw catalog path.
type catalogRow struct {
	id, display, version                   string
	description, methods                   any
	input, output, temperature, topP, topK any
}

func readCatalogRow(m map[string]any) (r catalogRow) {
	// Defaults only replace missing keys, not explicit null or zero.
	value := func(key string, fallback any) any {
		if v, ok := m[key]; ok {
			return v
		}
		return fallback
	}
	r.id, _ = m["id"].(string)
	r.display, _ = m["displayName"].(string)
	r.version, _ = m["version"].(string)
	r.description, r.methods = m["description"], m["supportedGenerationMethods"]
	r.input, r.output = value("inputTokenLimit", 1048576), value("outputTokenLimit", 8192)
	r.temperature, r.topP, r.topK = value("temperature", 1.0), value("topP", 0.95), value("topK", 64)
	return r
}

func (r catalogRow) entry(requested string) map[string]any {
	if r.display == "" {
		r.display = r.id
	}
	if strings.TrimSpace(r.version) == "" {
		r.version = "001"
	}
	if r.description == nil || r.description == "" {
		r.description = "Google " + r.display + " model"
	}
	methods := stringSliceAny(r.methods)
	filtered := make([]string, 0, len(methods))
	for _, method := range methods {
		if method != "createCachedContent" && method != "batchGenerateContent" {
			filtered = append(filtered, method)
		}
	}
	// Defaults apply only when the catalog supplied no methods, not when
	// filtering out unsupported operations left an explicitly empty result.
	if len(methods) == 0 {
		filtered = []string{"generateContent", "countTokens"}
	}
	// Display defaults use the canonical ID even when the caller asked for an alias.
	if requested != "" && !strings.EqualFold(r.id, requested) {
		r.id = requested
	}
	return map[string]any{
		"name": "models/" + r.id, "displayName": r.display,
		"description": r.description, "version": r.version,
		"inputTokenLimit": r.input, "outputTokenLimit": r.output,
		"temperature": r.temperature, "topP": r.topP, "topK": r.topK,
		"supportedGenerationMethods": filtered,
	}
}

// ListModelsResponse returns a Gemini-shaped model list.
func (d *Discovery) ListModelsResponse() []map[string]any {
	d.mu.RLock()
	rows := make([]catalogRow, len(d.models))
	for i, m := range d.models {
		rows[i] = readCatalogRow(m)
	}
	d.mu.RUnlock()
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if row.id != "" {
			out = append(out, row.entry(""))
		}
	}
	return out
}

// GetModel returns one Gemini-shaped model entry (matching id or alias) in O(1).
func (d *Discovery) GetModel(model string) (map[string]any, bool) {
	cleanRequested := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	name := strings.ToLower(cleanRequested)
	d.mu.RLock()
	row := readCatalogRow(d.cachedModelLocked(name))
	d.mu.RUnlock()
	if row.id == "" {
		return nil, false
	}
	return row.entry(cleanRequested), true
}
