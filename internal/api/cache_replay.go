package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"
)

const (
	// Cap each cached replay entry at 16 MiB so large media/image responses cannot exhaust memory.
	maxCacheReplayEntryBytes = 16 << 20
	// Safety cap for detached background producers when the client request carried no deadline.
	cacheReplayProducerMaxDuration = 15 * time.Minute
)

type cacheReplaySpec struct {
	key      string
	model    string
	protocol string
	stream   bool
}

type cacheReplaySpecKey struct{}

func withCacheReplaySpec(r *http.Request, spec cacheReplaySpec) *http.Request {
	if spec.key == "" {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), cacheReplaySpecKey{}, spec))
}

func getCacheReplaySpec(ctx context.Context) (cacheReplaySpec, bool) {
	spec, ok := ctx.Value(cacheReplaySpecKey{}).(cacheReplaySpec)
	return spec, ok && spec.key != ""
}

// shouldUseCacheReplay skips transparent replay when disabled or when the client
// opted into the explicit x-aistudio-run-key resume journal protocol.
func (s *Server) shouldUseCacheReplay(r *http.Request) bool {
	if s == nil || s.cacheReplay == nil || r == nil {
		return false
	}
	if strings.TrimSpace(r.Header.Get("x-aistudio-run-key")) != "" {
		return false
	}
	return config.CacheReplayConfig().Enabled
}

func replayScopeFromRequest(r *http.Request) string {
	if keyID := requestctx.KeyID(r.Context()); keyID != "" {
		return "key:" + keyID
	}
	return "anonymous"
}

func buildCacheReplayKey(r *http.Request, protocol, model string, stream bool, rawPayload any, anti *bool, extra map[string]any) string {
	normModel := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	envelope := map[string]any{
		"channel": protocol,
		"stream":  stream,
		"scope":   replayScopeFromRequest(r),
		"model":   normModel,
		"request": rawPayload,
	}
	if anti != nil || config.HideNativeThinking() || len(extra) > 0 {
		ex := make(map[string]any, len(extra)+2)
		for k, v := range extra {
			if v != nil {
				ex[k] = v
			}
		}
		if anti != nil {
			ex["anti_truncation"] = *anti
		}
		if config.HideNativeThinking() {
			ex["hide_native_thinking"] = true
		}
		if len(ex) > 0 {
			envelope["extra"] = ex
		}
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func (s *Server) maybeAttachCacheReplay(r *http.Request, protocol, model string, stream bool, rawPayload any, anti *bool, extra map[string]any) *http.Request {
	if !s.shouldUseCacheReplay(r) {
		return r
	}
	key := buildCacheReplayKey(r, protocol, model, stream, rawPayload, anti, extra)
	if key == "" {
		return r
	}
	return withCacheReplaySpec(r, cacheReplaySpec{
		key:      key,
		model:    strings.TrimPrefix(strings.TrimSpace(model), "models/"),
		protocol: protocol,
		stream:   stream,
	})
}

func parseSSEDataJSONObjects(chunk []byte) []map[string]any {
	text := strings.TrimSpace(string(chunk))
	if text == "" {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) == nil && obj != nil {
			out = append(out, obj)
		}
	}
	return out
}

func partHasMeaningfulContent(part map[string]any) bool {
	if part == nil {
		return false
	}
	if text, ok := part["text"].(string); ok && text != "" {
		return true
	}
	for _, k := range []string{"inlineData", "fileData", "functionCall", "executableCode"} {
		if part[k] != nil {
			return true
		}
	}
	return false
}

func chunkHasMeaningfulContent(chunk []byte) bool {
	if bytes.Contains(chunk, []byte("event: response.output_text.delta")) ||
		bytes.Contains(chunk, []byte("event: response.function_call_arguments.delta")) ||
		bytes.Contains(chunk, []byte("event: content_block_delta")) {
		return true
	}
	for _, obj := range parseSSEDataJSONObjects(chunk) {
		if cands, ok := obj["candidates"].([]any); ok {
			for _, raw := range cands {
				cand, _ := raw.(map[string]any)
				content, _ := cand["content"].(map[string]any)
				parts, _ := content["parts"].([]any)
				for _, p := range parts {
					if pm, ok := p.(map[string]any); ok && partHasMeaningfulContent(pm) {
						return true
					}
				}
			}
		}
		if choices, ok := obj["choices"].([]any); ok {
			for _, raw := range choices {
				ch, _ := raw.(map[string]any)
				delta, _ := ch["delta"].(map[string]any)
				if delta == nil {
					delta, _ = ch["message"].(map[string]any)
				}
				if delta != nil {
					if s, ok := delta["content"].(string); ok && s != "" {
						return true
					}
					if s, ok := delta["reasoning_content"].(string); ok && s != "" {
						return true
					}
					if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
						return true
					}
				}
			}
		}
		if delta, ok := obj["delta"].(map[string]any); ok {
			if s, ok := delta["text"].(string); ok && s != "" {
				return true
			}
			if s, ok := delta["thinking"].(string); ok && s != "" {
				return true
			}
			if s, ok := delta["partial_json"].(string); ok && s != "" {
				return true
			}
		}
		if s, ok := obj["delta"].(string); ok && s != "" {
			return true
		}
	}
	return false
}

func responseHasMeaningfulContent(resp map[string]any) bool {
	if resp == nil {
		return false
	}
	cands, ok := resp["candidates"].([]any)
	if !ok {
		return len(resp) > 0
	}
	for _, raw := range cands {
		cand, _ := raw.(map[string]any)
		content, _ := cand["content"].(map[string]any)
		parts, _ := content["parts"].([]any)
		for _, p := range parts {
			if pm, ok := p.(map[string]any); ok && partHasMeaningfulContent(pm) {
				return true
			}
		}
	}
	return false
}

func estimateJSONBytes(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return maxCacheReplayEntryBytes + 1
	}
	return len(b)
}

type replayChunk struct {
	data     []byte
	terminal bool
}

type replayStreamEntry struct {
	key         string
	model       string
	ttl         time.Duration
	createdAt   time.Time
	completedAt time.Time

	cond         *sync.Cond
	chunks       []replayChunk
	baseIdx      int
	totalBytes   int
	overflowed   bool
	hasContent   bool
	failed       bool
	delivered    bool
	done         bool
	preErrCode   int
	preErrMsg    string
	preErrState  string
	ready        bool
	subscribers  int
	nextSubID    int
	subOffsets   map[int]int
	usage        map[string]any
	finishReason string
	accountID    string
	accountName  string
	proxy        string
	cancel       context.CancelFunc
}

func (e *replayStreamEntry) isExpiredLocked(now time.Time) bool {
	if e.delivered || e.overflowed || e.failed {
		return true
	}
	if !e.done {
		return false
	}
	if !e.hasContent || len(e.chunks) == 0 {
		return true
	}
	ts := e.completedAt
	if ts.IsZero() {
		ts = e.createdAt
	}
	return now.Sub(ts) > e.ttl
}

func (e *replayStreamEntry) trimOverflowLocked() {
	if !e.overflowed || len(e.chunks) == 0 {
		return
	}
	if len(e.subOffsets) == 0 {
		e.baseIdx += len(e.chunks)
		e.chunks = nil
		return
	}
	minIdx := -1
	for _, off := range e.subOffsets {
		if minIdx < 0 || off < minIdx {
			minIdx = off
		}
	}
	drop := minIdx - e.baseIdx
	if drop <= 0 {
		return
	}
	if drop >= len(e.chunks) {
		e.baseIdx += len(e.chunks)
		e.chunks = nil
		return
	}
	remaining := append([]replayChunk(nil), e.chunks[drop:]...)
	e.chunks = remaining
	e.baseIdx += drop
}

type replayCompleteEntry struct {
	key         string
	model       string
	ttl         time.Duration
	createdAt   time.Time
	completedAt time.Time

	done         bool
	failed       bool
	uncacheable  bool
	delivered    bool
	waiters      int
	resp         map[string]any
	err          error
	usage        map[string]any
	finishReason string
	accountID    string
	accountName  string
	proxy        string
	readyCh      chan struct{}
	cancel       context.CancelFunc
}

func (e *replayCompleteEntry) isExpiredLocked(now time.Time) bool {
	if e.delivered || e.failed || e.uncacheable {
		return true
	}
	if !e.done {
		return false
	}
	ts := e.completedAt
	if ts.IsZero() {
		ts = e.createdAt
	}
	return now.Sub(ts) > e.ttl
}

type cacheReplayRegistry struct {
	mu       sync.Mutex
	closed   bool
	streams  map[string]*replayStreamEntry
	complete map[string]*replayCompleteEntry
}

func newCacheReplayRegistry() *cacheReplayRegistry {
	return &cacheReplayRegistry{
		streams:  map[string]*replayStreamEntry{},
		complete: map[string]*replayCompleteEntry{},
	}
}

func (r *cacheReplayRegistry) close() {
	r.mu.Lock()
	r.closed = true
	var cancels []context.CancelFunc
	for k, e := range r.streams {
		if e.cancel != nil {
			cancels = append(cancels, e.cancel)
		}
		delete(r.streams, k)
	}
	for k, e := range r.complete {
		if e.cancel != nil {
			cancels = append(cancels, e.cancel)
		}
		delete(r.complete, k)
	}
	r.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (r *cacheReplayRegistry) clearCompleted() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	removed := 0
	for k, e := range r.streams {
		if e.done || e.delivered {
			delete(r.streams, k)
			removed++
		}
	}
	for k, e := range r.complete {
		if e.done || e.delivered {
			delete(r.complete, k)
			removed++
		}
	}
	return removed
}

func (r *cacheReplayRegistry) stats() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.pruneStreamsLocked(now, 0)
	r.pruneCompleteLocked(now, 0)
	streamActive, streamReady := 0, 0
	for _, e := range r.streams {
		if !e.done {
			streamActive++
		} else if !e.delivered && !e.failed && !e.overflowed && e.hasContent {
			streamReady++
		}
	}
	completeActive, completeReady := 0, 0
	for _, e := range r.complete {
		if !e.done {
			completeActive++
		} else if !e.delivered && !e.failed && !e.uncacheable {
			completeReady++
		}
	}
	return map[string]int{
		"stream_active":   streamActive,
		"stream_ready":    streamReady,
		"complete_active": completeActive,
		"complete_ready":  completeReady,
	}
}

func (r *cacheReplayRegistry) pruneStreamsLocked(now time.Time, maxEntries int) {
	for k, e := range r.streams {
		if e.isExpiredLocked(now) {
			delete(r.streams, k)
		}
	}
	if maxEntries <= 0 || len(r.streams) <= maxEntries {
		return
	}
	type candidate struct {
		key string
		ts  time.Time
	}
	var done []candidate
	for k, e := range r.streams {
		if e.done {
			ts := e.completedAt
			if ts.IsZero() {
				ts = e.createdAt
			}
			done = append(done, candidate{key: k, ts: ts})
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].ts.Before(done[j].ts) })
	for len(r.streams) > maxEntries && len(done) > 0 {
		delete(r.streams, done[0].key)
		done = done[1:]
	}
}

func (r *cacheReplayRegistry) pruneCompleteLocked(now time.Time, maxEntries int) {
	for k, e := range r.complete {
		if e.isExpiredLocked(now) {
			delete(r.complete, k)
		}
	}
	if maxEntries <= 0 || len(r.complete) <= maxEntries {
		return
	}
	type candidate struct {
		key string
		ts  time.Time
	}
	var done []candidate
	for k, e := range r.complete {
		if e.done {
			ts := e.completedAt
			if ts.IsZero() {
				ts = e.createdAt
			}
			done = append(done, candidate{key: k, ts: ts})
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].ts.Before(done[j].ts) })
	for len(r.complete) > maxEntries && len(done) > 0 {
		delete(r.complete, done[0].key)
		done = done[1:]
	}
}

func (r *cacheReplayRegistry) markStreamDelivered(e *replayStreamEntry) {
	r.mu.Lock()
	e.delivered = true
	if r.streams[e.key] == e {
		delete(r.streams, e.key)
	}
	r.mu.Unlock()
}

func (r *cacheReplayRegistry) markCompleteDelivered(e *replayCompleteEntry) {
	r.mu.Lock()
	e.delivered = true
	if r.complete[e.key] == e {
		delete(r.complete, e.key)
	}
	r.mu.Unlock()
}

func (s *Server) detachedProducerContext(reqCtx context.Context) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(reqCtx)
	if s.lifetime != nil {
		ctx, cancel := context.WithCancel(base)
		stop := context.AfterFunc(s.lifetime, cancel)
		if dl, ok := reqCtx.Deadline(); ok {
			dctx, dcancel := context.WithDeadline(ctx, dl)
			return dctx, func() {
				dcancel()
				stop()
				cancel()
			}
		}
		tctx, tcancel := context.WithTimeout(ctx, cacheReplayProducerMaxDuration)
		return tctx, func() {
			tcancel()
			stop()
			cancel()
		}
	}
	return context.WithTimeout(base, cacheReplayProducerMaxDuration)
}

func (r *cacheReplayRegistry) acquireComplete(key, model string, cfg config.CacheReplaySettings, cancel context.CancelFunc) (*replayCompleteEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.pruneCompleteLocked(now, cfg.MaxEntries)
	if existing, ok := r.complete[key]; ok && !existing.isExpiredLocked(now) {
		existing.waiters++
		return existing, true
	}
	if r.closed {
		return nil, false
	}
	entry := &replayCompleteEntry{
		key:       key,
		model:     model,
		ttl:       time.Duration(cfg.TTLSeconds) * time.Second,
		createdAt: now,
		waiters:   1,
		readyCh:   make(chan struct{}),
		cancel:    cancel,
	}
	r.complete[key] = entry
	r.pruneCompleteLocked(now, cfg.MaxEntries)
	return entry, false
}

func cloneReplayUsage(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	dst := maps.Clone(src)
	if details, ok := src["completion_tokens_details"].(map[string]any); ok && len(details) > 0 {
		dst["completion_tokens_details"] = maps.Clone(details)
	}
	return dst
}

func replayInt(v any) (int, bool) {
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

func normalizeGeminiReplayUsage(um map[string]any) map[string]any {
	if len(um) == 0 {
		return nil
	}
	prompt, hasPrompt := replayInt(um["promptTokenCount"])
	visible, hasVisible := replayInt(um["candidatesTokenCount"])
	reasoning, hasReasoning := replayInt(um["thoughtsTokenCount"])
	cached, hasCached := replayInt(um["cachedContentTokenCount"])
	total, hasTotal := replayInt(um["totalTokenCount"])
	completion := visible + reasoning
	if (!hasTotal || total == 0) && (prompt > 0 || completion > 0) {
		total = prompt + completion
		hasTotal = true
	}
	out := map[string]any{}
	if hasPrompt {
		out["prompt_tokens"] = prompt
	}
	if hasVisible || hasReasoning {
		out["completion_tokens"] = completion
		out["completion_tokens_details"] = map[string]any{
			"visible_tokens":   visible,
			"reasoning_tokens": reasoning,
		}
	}
	if hasCached {
		out["cached_tokens"] = cached
	}
	if hasTotal {
		out["total_tokens"] = total
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeCompatReplayUsage(u map[string]any) map[string]any {
	if len(u) == 0 {
		return nil
	}
	out := map[string]any{}
	if v, ok := replayInt(u["prompt_tokens"]); ok {
		out["prompt_tokens"] = v
	} else if v, ok := replayInt(u["input_tokens"]); ok {
		out["prompt_tokens"] = v
	}
	if v, ok := replayInt(u["completion_tokens"]); ok {
		out["completion_tokens"] = v
	} else if v, ok := replayInt(u["output_tokens"]); ok {
		out["completion_tokens"] = v
	}
	if v, ok := replayInt(u["total_tokens"]); ok {
		out["total_tokens"] = v
	}
	if v, ok := replayInt(u["cached_tokens"]); ok {
		out["cached_tokens"] = v
	} else if v, ok := replayInt(u["cache_read_input_tokens"]); ok {
		out["cached_tokens"] = v
	} else if pd, ok := u["prompt_tokens_details"].(map[string]any); ok {
		if v, ok := replayInt(pd["cached_tokens"]); ok {
			out["cached_tokens"] = v
		}
	} else if id, ok := u["input_tokens_details"].(map[string]any); ok {
		if v, ok := replayInt(id["cached_tokens"]); ok {
			out["cached_tokens"] = v
		}
	}
	if cd, ok := u["completion_tokens_details"].(map[string]any); ok && len(cd) > 0 {
		out["completion_tokens_details"] = maps.Clone(cd)
	} else if od, ok := u["output_tokens_details"].(map[string]any); ok && len(od) > 0 {
		if v, ok := replayInt(od["reasoning_tokens"]); ok {
			out["completion_tokens_details"] = map[string]any{"reasoning_tokens": v}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mergeReplayUsage(base, delta map[string]any) map[string]any {
	if len(delta) == 0 {
		return base
	}
	merged := cloneReplayUsage(base)
	if merged == nil {
		merged = map[string]any{}
	}
	for k, v := range delta {
		if k == "completion_tokens_details" {
			if dm, ok := v.(map[string]any); ok && len(dm) > 0 {
				merged[k] = maps.Clone(dm)
			}
			continue
		}
		merged[k] = v
	}
	return merged
}

func extractUsageAndFinish(resp map[string]any) (map[string]any, string) {
	if resp == nil {
		return nil, ""
	}
	var usage map[string]any
	if um, ok := resp["usageMetadata"].(map[string]any); ok && len(um) > 0 {
		usage = normalizeGeminiReplayUsage(um)
	}
	reason := ""
	if cands, ok := resp["candidates"].([]any); ok && len(cands) > 0 {
		if cm, ok := cands[0].(map[string]any); ok {
			reason = stringValue(cm["finishReason"])
		}
	}
	return usage, reason
}

func extractStreamUsageAndFinish(obj map[string]any) (map[string]any, string) {
	var usage map[string]any
	var reason string
	if um, ok := obj["usageMetadata"].(map[string]any); ok && len(um) > 0 {
		usage = mergeReplayUsage(usage, normalizeGeminiReplayUsage(um))
	}
	if msg, ok := obj["message"].(map[string]any); ok {
		if u, ok := msg["usage"].(map[string]any); ok && len(u) > 0 {
			usage = mergeReplayUsage(usage, normalizeCompatReplayUsage(u))
		}
	}
	if u, ok := obj["usage"].(map[string]any); ok && len(u) > 0 {
		usage = mergeReplayUsage(usage, normalizeCompatReplayUsage(u))
	}
	if resp, ok := obj["response"].(map[string]any); ok {
		if u, ok := resp["usage"].(map[string]any); ok && len(u) > 0 {
			usage = mergeReplayUsage(usage, normalizeCompatReplayUsage(u))
		}
		if st := stringValue(resp["status"]); st != "" && reason == "" {
			reason = st
		}
	}
	if cands, ok := obj["candidates"].([]any); ok && len(cands) > 0 {
		if cm, ok := cands[0].(map[string]any); ok {
			if fr := stringValue(cm["finishReason"]); fr != "" {
				reason = fr
			}
		}
	}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if ch, ok := choices[0].(map[string]any); ok {
			if fr := stringValue(ch["finish_reason"]); fr != "" {
				reason = fr
			}
		}
	}
	if delta, ok := obj["delta"].(map[string]any); ok {
		if sr := stringValue(delta["stop_reason"]); sr != "" {
			reason = sr
		}
	}
	return usage, reason
}

func applyReplayMetadata(ctx context.Context, model string, usage map[string]any, finishReason, accountID, accountName, proxy string) {
	tracker := requestctx.GetTracker(ctx)
	if tracker == nil {
		return
	}
	if model != "" && tracker.Snapshot().Model == "" {
		tracker.SetModel(model, model)
	}
	if accountID != "" || accountName != "" || proxy != "" {
		tracker.SetAccount(accountID, accountName, proxy)
	}
	if len(usage) > 0 {
		tracker.SetUsage(cloneReplayUsage(usage))
	}
	if finishReason != "" {
		tracker.SetFinishReason(finishReason)
	}
}

func (r *cacheReplayRegistry) captureCompleteAttribution(entry *replayCompleteEntry, ctx context.Context) {
	pt := requestctx.GetTracker(ctx)
	if pt == nil {
		return
	}
	snap := pt.Snapshot()
	if snap.AccountID == "" && snap.AccountName == "" && snap.Proxy == "" {
		return
	}
	r.mu.Lock()
	entry.accountID = snap.AccountID
	entry.accountName = snap.AccountName
	entry.proxy = snap.Proxy
	r.mu.Unlock()
}

func (r *cacheReplayRegistry) captureStreamAttribution(entry *replayStreamEntry, ctx context.Context) {
	pt := requestctx.GetTracker(ctx)
	if pt == nil {
		return
	}
	snap := pt.Snapshot()
	if snap.AccountID == "" && snap.AccountName == "" && snap.Proxy == "" {
		return
	}
	r.mu.Lock()
	entry.accountID = snap.AccountID
	entry.accountName = snap.AccountName
	entry.proxy = snap.Proxy
	r.mu.Unlock()
}

func (r *cacheReplayRegistry) setStreamMetadata(entry *replayStreamEntry, usage map[string]any, finishReason string) {
	if len(usage) == 0 && finishReason == "" {
		return
	}
	r.mu.Lock()
	if len(usage) > 0 {
		entry.usage = cloneReplayUsage(usage)
	}
	if finishReason != "" {
		entry.finishReason = finishReason
	}
	r.mu.Unlock()
}

func (r *cacheReplayRegistry) finishComplete(entry *replayCompleteEntry, resp map[string]any, err error) {
	keep := err == nil && config.CacheReplayConfig().Enabled && responseHasMeaningfulContent(resp) && estimateJSONBytes(resp) <= maxCacheReplayEntryBytes
	usage, finishReason := extractUsageAndFinish(resp)
	r.mu.Lock()
	entry.resp = resp
	entry.err = err
	entry.usage = cloneReplayUsage(usage)
	entry.finishReason = finishReason
	entry.done = true
	entry.completedAt = time.Now()
	entry.cancel = nil
	if err != nil {
		entry.failed = true
	} else if !keep {
		entry.uncacheable = true
	}
	shouldEvict := !keep || entry.delivered
	if shouldEvict && r.complete[entry.key] == entry {
		delete(r.complete, entry.key)
	}
	waiters := entry.waiters
	close(entry.readyCh)
	r.mu.Unlock()
	if !shouldEvict && waiters == 0 {
		logging.Info("cache_replay", "后台续收非流式完成并暂存等待回放: key=%s model=%s", entry.key[:min(10, len(entry.key))], entry.model)
	}
}

func (r *cacheReplayRegistry) releaseCompleteWaiter(entry *replayCompleteEntry) {
	r.mu.Lock()
	if entry.waiters > 0 {
		entry.waiters--
	}
	r.mu.Unlock()
}

func (r *cacheReplayRegistry) acquireStream(key, model string, cfg config.CacheReplaySettings, cancel context.CancelFunc) (*replayStreamEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.pruneStreamsLocked(now, cfg.MaxEntries)
	if existing, ok := r.streams[key]; ok && !existing.isExpiredLocked(now) {
		return existing, true
	}
	if r.closed {
		return nil, false
	}
	entry := &replayStreamEntry{
		key:        key,
		model:      model,
		ttl:        time.Duration(cfg.TTLSeconds) * time.Second,
		createdAt:  now,
		subOffsets: map[int]int{},
		cancel:     cancel,
	}
	entry.cond = sync.NewCond(&r.mu)
	r.streams[key] = entry
	r.pruneStreamsLocked(now, cfg.MaxEntries)
	return entry, false
}

func (r *cacheReplayRegistry) setStreamReady(entry *replayStreamEntry, preCode int, preMsg, preState string) {
	r.mu.Lock()
	entry.ready = true
	if preCode != 0 {
		entry.preErrCode = preCode
		entry.preErrMsg = preMsg
		entry.preErrState = preState
		entry.failed = true
		entry.done = true
		entry.completedAt = time.Now()
		if r.streams[entry.key] == entry {
			delete(r.streams, entry.key)
		}
	}
	entry.cond.Broadcast()
	r.mu.Unlock()
}

// pushStreamChunk appends one encoded SSE frame and enforces the 16 MiB cap.
// Returns false when the entry overflowed and no subscribers remain.
func (r *cacheReplayRegistry) pushStreamChunk(entry *replayStreamEntry, data []byte, terminal, isErr bool) bool {
	if len(data) == 0 {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if isErr {
		entry.failed = true
	}
	if !isErr {
		for _, obj := range parseSSEDataJSONObjects(data) {
			u, fr := extractStreamUsageAndFinish(obj)
			if len(u) > 0 {
				entry.usage = mergeReplayUsage(entry.usage, u)
			}
			if fr != "" {
				entry.finishReason = fr
			}
		}
	}
	if !entry.hasContent && !isErr && chunkHasMeaningfulContent(data) {
		entry.hasContent = true
	}
	cloned := bytes.Clone(data)
	if !entry.overflowed {
		if entry.totalBytes+len(cloned) <= maxCacheReplayEntryBytes {
			entry.chunks = append(entry.chunks, replayChunk{data: cloned, terminal: terminal})
			entry.totalBytes += len(cloned)
			entry.cond.Broadcast()
			return true
		}
		entry.overflowed = true
		if r.streams[entry.key] == entry {
			delete(r.streams, entry.key)
		}
		logging.Warning("cache_replay", "流式缓存超出单条上限(16 MiB)，改为滑动释放: key=%s model=%s", entry.key[:min(10, len(entry.key))], entry.model)
		if entry.subscribers == 0 {
			entry.cond.Broadcast()
			return false
		}
	}
	if entry.subscribers == 0 {
		entry.cond.Broadcast()
		return false
	}
	entry.chunks = append(entry.chunks, replayChunk{data: cloned, terminal: terminal})
	entry.trimOverflowLocked()
	entry.cond.Broadcast()
	return true
}

func (r *cacheReplayRegistry) finishStream(entry *replayStreamEntry, canceled bool) {
	keepConfig := config.CacheReplayConfig().Enabled
	r.mu.Lock()
	if canceled {
		entry.failed = true
	}
	entry.ready = true
	entry.done = true
	entry.completedAt = time.Now()
	entry.cancel = nil
	shouldEvict := entry.failed || entry.overflowed || !entry.hasContent || len(entry.chunks) == 0 || entry.delivered || !keepConfig
	if shouldEvict && r.streams[entry.key] == entry {
		delete(r.streams, entry.key)
	}
	subs := entry.subscribers
	chunkCount := len(entry.chunks)
	totalBytes := entry.totalBytes
	entry.cond.Broadcast()
	r.mu.Unlock()
	if !shouldEvict && subs == 0 {
		logging.Info("cache_replay", "后台续收流式完成并暂存等待回放: key=%s model=%s chunks=%d bytes=%d", entry.key[:min(10, len(entry.key))], entry.model, chunkCount, totalBytes)
	}
}

func (s *Server) serveUnaryWithCacheReplay(
	w http.ResponseWriter,
	r *http.Request,
	spec cacheReplaySpec,
	run func(ctx context.Context) (map[string]any, error),
	formatOK func(resp map[string]any) any,
) {
	cfg := config.CacheReplayConfig()
	prodCtx, prodCancel := s.detachedProducerContext(r.Context())
	entry, hit := s.cacheReplay.acquireComplete(spec.key, spec.model, cfg, prodCancel)
	if entry == nil {
		prodCancel()
		s.serveUnaryRaw(w, r, run, formatOK)
		return
	}
	if hit {
		prodCancel()
		logging.Info("cache_replay", "命中非流式缓存回放: key=%s model=%s", spec.key[:min(10, len(spec.key))], spec.model)
		requestctx.RecordEvent(r.Context(), "cache_replay_hit", "命中断连缓存回放（0 次上游请求）")
		w.Header().Set("X-Cache-Replay", "hit")
	} else {
		w.Header().Set("X-Cache-Replay", "miss")
		go func() {
			defer prodCancel()
			resp, err := run(prodCtx)
			s.cacheReplay.captureCompleteAttribution(entry, prodCtx)
			s.cacheReplay.finishComplete(entry, resp, err)
		}()
	}
	defer s.cacheReplay.releaseCompleteWaiter(entry)

	sw := &sseWriter{w: w, sendTimeout: s.streamSendTimeout()}
	respond := func(result map[string]any, err error, committed bool) {
		out := &unaryJSONWriter{stream: sw, status: http.StatusOK, committed: committed}
		failure := func(status int, message, statusStr string) any {
			out.status = status
			requestctx.GetTracker(r.Context()).SetFailure(status, message)
			if committed && r.URL.Path == "/v1/responses" {
				return application.ResponsesUnaryFailure(r.Context(), status, message)
			}
			return modelErrorBody(r, status, message, statusStr)
		}
		var body any
		if err != nil {
			body = failure(domain.ClassifyPayload(err))
		} else {
			body = formatOK(result)
		}
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(body); err != nil && !sw.closed {
			_ = enc.Encode(failure(http.StatusInternalServerError, "Unable to encode model response", "INTERNAL"))
		}
	}

	committed := false
	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if s.Settings != nil && s.Settings.NonstreamKeepalive {
		ticker = time.NewTicker(s.heartbeatInterval())
		defer ticker.Stop()
		tickCh = ticker.C
	}
	for {
		select {
		case <-entry.readyCh:
			if r.Context().Err() != nil {
				return
			}
			s.cacheReplay.mu.Lock()
			resp, err := entry.resp, entry.err
			var usage map[string]any
			var finishReason, accountID, accountName, proxy string
			if hit {
				accountID, accountName, proxy = entry.accountID, entry.accountName, entry.proxy
				if err == nil {
					usage = cloneReplayUsage(entry.usage)
					finishReason = entry.finishReason
				}
			}
			s.cacheReplay.mu.Unlock()
			if hit {
				applyReplayMetadata(r.Context(), spec.model, usage, finishReason, accountID, accountName, proxy)
			}
			respond(resp, err, committed)
			if err == nil && r.Context().Err() == nil && !sw.closed {
				s.cacheReplay.markCompleteDelivered(entry)
			}
			return
		case <-tickCh:
			if !committed {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-cache, no-transform")
				w.Header().Set("X-Accel-Buffering", "no")
				sw.applyDeadlineLocked()
				w.WriteHeader(http.StatusOK)
				committed = true
			}
			if err := sw.write(" \n"); err != nil {
				return
			}
		case <-r.Context().Done():
			// Leave the detached producer running so reconnect can replay it.
			return
		}
	}
}

func (s *Server) serveStreamSubscriber(w http.ResponseWriter, r *http.Request, entry *replayStreamEntry, hit bool) {
	reg := s.cacheReplay
	ctx := r.Context()
	stopWake := context.AfterFunc(ctx, func() {
		reg.mu.Lock()
		entry.cond.Broadcast()
		reg.mu.Unlock()
	})
	defer stopWake()

	// Wait until producer reports initial HTTP status or errors before headers.
	reg.mu.Lock()
	interval := s.heartbeatInterval()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	timerCh := timer.C
	heartbeatDone := make(chan struct{})
	defer close(heartbeatDone)
	go func() {
		select {
		case <-timerCh:
			reg.mu.Lock()
			entry.cond.Broadcast()
			reg.mu.Unlock()
		case <-heartbeatDone:
		}
	}()

	headersCommitted := false
	var sw *sseWriter
	var stopHB func()
	commitHeaders := func(sendKeepalive bool) {
		if headersCommitted {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("X-Accel-Buffering", "no")
		if hit {
			w.Header().Set("X-Cache-Replay", "hit")
		} else {
			w.Header().Set("X-Cache-Replay", "miss")
		}
		w.WriteHeader(http.StatusOK)
		sw = &sseWriter{w: w, sendTimeout: s.streamSendTimeout()}
		hb := modelHeartbeat(protocolFromPath(r.URL.Path))
		if sendKeepalive {
			_ = sw.write(hb)
		}
		stopHB = startHeartbeat(sw, interval, hb, nil)
		headersCommitted = true
	}

	preWaitStart := time.Now()
	for !entry.ready && !entry.done && ctx.Err() == nil {
		if !headersCommitted && time.Since(preWaitStart) >= interval {
			reg.mu.Unlock()
			commitHeaders(true)
			reg.mu.Lock()
			break
		}
		entry.cond.Wait()
	}
	if ctx.Err() != nil {
		reg.mu.Unlock()
		if stopHB != nil {
			stopHB()
		}
		return
	}
	if !entry.ready && headersCommitted {
		for !entry.ready && !entry.done && ctx.Err() == nil {
			entry.cond.Wait()
		}
	}
	if ctx.Err() != nil {
		reg.mu.Unlock()
		if stopHB != nil {
			stopHB()
		}
		return
	}
	if entry.preErrCode != 0 {
		code, msg, state := entry.preErrCode, entry.preErrMsg, entry.preErrState
		accountID, accountName, proxy := entry.accountID, entry.accountName, entry.proxy
		reg.mu.Unlock()
		if hit {
			applyReplayMetadata(ctx, entry.model, nil, "", accountID, accountName, proxy)
		}
		if stopHB != nil {
			stopHB()
		}
		if !headersCommitted {
			s.writeModelError(w, r, code, msg, state)
		} else if sw != nil {
			_ = sw.eventWithKind("", modelErrorBody(r, code, msg, state), terminalSSEFrame)
		}
		return
	}

	entry.nextSubID++
	subID := entry.nextSubID
	entry.subscribers++
	idx := entry.baseIdx
	entry.subOffsets[subID] = idx
	reg.mu.Unlock()

	if !headersCommitted {
		commitHeaders(false)
	}
	defer func() {
		if stopHB != nil {
			stopHB()
		}
	}()

	completedCleanly := false
	defer func() {
		reg.mu.Lock()
		delete(entry.subOffsets, subID)
		if entry.subscribers > 0 {
			entry.subscribers--
		}
		if entry.overflowed {
			entry.trimOverflowLocked()
			if entry.subscribers == 0 && !entry.done && entry.cancel != nil {
				cancel := entry.cancel
				entry.cancel = nil
				reg.mu.Unlock()
				cancel()
				return
			}
		}
		reg.mu.Unlock()
		if completedCleanly {
			reg.markStreamDelivered(entry)
		}
	}()

	for {
		reg.mu.Lock()
		if idx < entry.baseIdx {
			idx = entry.baseIdx
		}
		entry.subOffsets[subID] = idx
		for idx >= entry.baseIdx+len(entry.chunks) && !entry.done && ctx.Err() == nil {
			entry.cond.Wait()
		}
		if ctx.Err() != nil {
			reg.mu.Unlock()
			return
		}
		if idx < entry.baseIdx {
			idx = entry.baseIdx
		}
		rel := idx - entry.baseIdx
		if rel < len(entry.chunks) {
			chunk := entry.chunks[rel]
			idx++
			entry.subOffsets[subID] = idx
			if entry.overflowed {
				entry.trimOverflowLocked()
			}
			reg.mu.Unlock()
			if chunk.terminal && stopHB != nil {
				stopHB()
			}
			if err := sw.writeBytes(chunk.data); err != nil {
				return
			}
			continue
		}
		failed := entry.failed
		var usage map[string]any
		var finishReason, accountID, accountName, proxy string
		if hit {
			accountID, accountName, proxy = entry.accountID, entry.accountName, entry.proxy
			if !failed {
				usage = cloneReplayUsage(entry.usage)
				finishReason = entry.finishReason
			}
		}
		reg.mu.Unlock()
		if !failed && ctx.Err() == nil {
			completedCleanly = true
			if hit {
				applyReplayMetadata(ctx, entry.model, usage, finishReason, accountID, accountName, proxy)
			}
		} else if hit {
			applyReplayMetadata(ctx, entry.model, nil, "", accountID, accountName, proxy)
		}
		return
	}
}

func formatSSEEventBytes(event string, data any) ([]byte, error) {
	var payload bytes.Buffer
	enc := json.NewEncoder(&payload)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return nil, err
	}
	raw := bytes.TrimSuffix(payload.Bytes(), []byte("\n"))
	var buf bytes.Buffer
	if event != "" {
		buf.WriteString("event: ")
		buf.WriteString(event)
		buf.WriteByte('\n')
	}
	buf.WriteString("data: ")
	buf.Write(raw)
	buf.WriteString("\n\n")
	return buf.Bytes(), nil
}

func (s *Server) serveModelStreamWithCacheReplay(
	w http.ResponseWriter,
	r *http.Request,
	spec cacheReplaySpec,
	req *application.GeminiRequest,
	anti *bool,
	model string,
	includeUsage bool,
) {
	cfg := config.CacheReplayConfig()
	prodCtx, prodCancel := s.detachedProducerContext(r.Context())
	entry, hit := s.cacheReplay.acquireStream(spec.key, spec.model, cfg, prodCancel)
	if entry == nil {
		prodCancel()
		s.serveModelStreamRaw(w, r, req, anti, model, includeUsage)
		return
	}
	if hit {
		prodCancel()
		logging.Info("cache_replay", "命中流式缓存回放: key=%s model=%s", spec.key[:min(10, len(spec.key))], spec.model)
		requestctx.RecordEvent(r.Context(), "cache_replay_hit", "命中断连缓存回放（0 次上游请求）")
		s.serveStreamSubscriber(w, r, entry, true)
		return
	}

	protocol := protocolFromPath(r.URL.Path)
	nativeSDK := needsNativeSDKTerminal(r)
	stopSeqs := application.ExtractStopSequences(req)
	reqCtx := r.Context()
	// Run the upstream producer detached from the physical subscriber connection.
	go func() {
		canceled := false
		defer func() {
			s.cacheReplay.captureStreamAttribution(entry, prodCtx)
			if !canceled && prodCtx.Err() == nil {
				if pt := requestctx.GetTracker(prodCtx); pt != nil {
					snap := pt.Snapshot()
					s.cacheReplay.setStreamMetadata(entry, snap.Usage, snap.FinishReason)
				}
			}
			prodCancel()
			s.cacheReplay.finishStream(entry, canceled || prodCtx.Err() != nil)
		}()
		original, err := s.Service.StreamGenerateContent(prodCtx, req.Model, req, anti, protocol == "claude")
		if err != nil {
			status, message, statusStr := domain.ClassifyPayload(err)
			if reqCtx.Err() == nil {
				requestctx.GetTracker(reqCtx).SetFailure(status, message)
			}
			s.cacheReplay.captureStreamAttribution(entry, prodCtx)
			s.cacheReplay.setStreamReady(entry, status, message, statusStr)
			canceled = true
			return
		}
		defer func() {
			for range original {
			}
		}()
		delivery, stopDelivery := context.WithCancel(prodCtx)
		defer stopDelivery()
		streamFrames, ready := forwardModelFrames(prodCtx, delivery, original)
		first, ok := <-ready
		if !ok {
			s.cacheReplay.captureStreamAttribution(entry, prodCtx)
			s.cacheReplay.setStreamReady(entry, 502, "upstream stream closed without response", "UNAVAILABLE")
			canceled = true
			return
		}
		if first.code != 0 {
			s.cacheReplay.captureStreamAttribution(entry, prodCtx)
			s.cacheReplay.setStreamReady(entry, first.code, first.message, first.status)
			canceled = true
			return
		}
		s.cacheReplay.captureStreamAttribution(entry, prodCtx)
		s.cacheReplay.setStreamReady(entry, 0, "", "")

		if protocol == "gemini" {
			defer application.FinishNativeSignatureTrace(reqCtx)
			for frame := range application.NativeStreamFrames(delivery, streamFrames, nativeSDK) {
				_, _, _, isErr := extractFrameError(frame)
				terminal := isErr || hasFinishReason(frame)
				if isErr {
					frame = map[string]any{"error": frame["error"]}
				}
				encoded, encErr := formatSSEEventBytes("", frame)
				if encErr != nil {
					canceled = true
					return
				}
				if !s.cacheReplay.pushStreamChunk(entry, encoded, terminal, isErr) {
					canceled = true
					return
				}
				application.RecordNativeStreamSignatures(reqCtx, frame)
			}
			return
		}

		var events <-chan application.StreamEvent
		switch protocol {
		case "openai":
			events = application.OpenAIStreamWithContext(delivery, streamFrames, model, includeUsage, stopSeqs...)
		case "claude":
			events = application.ClaudeStreamWithContext(delivery, streamFrames, model, stopSeqs...)
		case "responses":
			events = application.ResponsesStreamWithContext(delivery, streamFrames, model)
		}
		hadError := false
		for event := range events {
			var payload any = event.Data
			_, _, _, isErr := extractFrameError(event.Data)
			if protocol == "openai" && isErr {
				code, message, statusStr, _ := extractFrameError(event.Data)
				payload = modelErrorBody(r, code, message, statusStr)
				hadError = true
			}
			terminal := isErr
			switch event.Event {
			case "message_stop", "error", "response.completed", "response.incomplete", "response.failed":
				terminal = true
				if event.Event == "error" || event.Event == "response.failed" {
					hadError = true
				}
			}
			encoded, encErr := formatSSEEventBytes(event.Event, payload)
			if encErr != nil {
				canceled = true
				return
			}
			if !s.cacheReplay.pushStreamChunk(entry, encoded, terminal, isErr || event.Event == "error" || event.Event == "response.failed") {
				canceled = true
				return
			}
		}
		if protocol == "openai" && !hadError && prodCtx.Err() == nil {
			s.cacheReplay.pushStreamChunk(entry, []byte("data: [DONE]\n\n"), true, false)
		}
	}()

	s.serveStreamSubscriber(w, r, entry, false)
}
