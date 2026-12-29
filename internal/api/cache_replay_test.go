package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/requestctx"
)

func enableCacheReplayConfig(t *testing.T, yamlText string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", path)
	config.Invalidate()
	t.Cleanup(config.Invalidate)
}

func TestCacheReplayFingerprintIsolation(t *testing.T) {
	enableCacheReplayConfig(t, "enhancements:\n  cache_replay:\n    enabled: true\n")
	reqA := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqA = reqA.WithContext(requestctx.WithKeyID(reqA.Context(), "key-a"))
	reqB := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqB = reqB.WithContext(requestctx.WithKeyID(reqB.Context(), "key-b"))
	payload := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}

	kA := buildCacheReplayKey(reqA, "openai", "gemini-4-neon", false, payload, nil, nil)
	kB := buildCacheReplayKey(reqB, "openai", "gemini-4-neon", false, payload, nil, nil)
	if kA == kB {
		t.Fatal("different API keys must not share replay cache key")
	}

	antiTrue := true
	kAnti := buildCacheReplayKey(reqA, "openai", "gemini-4-neon", false, payload, &antiTrue, nil)
	if kA == kAnti {
		t.Fatal("anti_truncation flag must be included in replay key")
	}

	kModel := buildCacheReplayKey(reqA, "openai", "gemini-4-neon-low", false, payload, nil, nil)
	if kA == kModel {
		t.Fatal("different model variants must not share replay cache key")
	}

	// Toggling hide_native_thinking changes fingerprint.
	enableCacheReplayConfig(t, "enhancements:\n  hide_native_thinking:\n    enabled: true\n  cache_replay:\n    enabled: true\n")
	kHidden := buildCacheReplayKey(reqA, "openai", "gemini-4-neon", false, payload, nil, nil)
	if kA == kHidden {
		t.Fatal("hide_native_thinking toggle must change replay cache key")
	}

	// Explicit x-aistudio-run-key bypasses transparent cache replay.
	srv := &Server{cacheReplay: newCacheReplayRegistry()}
	reqResume := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqResume.Header.Set("x-aistudio-run-key", "11111111-1111-4111-8111-111111111111")
	if srv.shouldUseCacheReplay(reqResume) {
		t.Fatal("explicit resume key must bypass transparent cache replay")
	}
}

func TestCacheReplayUnaryDisconnectAndOneShotAndDedup(t *testing.T) {
	enableCacheReplayConfig(t, "enhancements:\n  cache_replay:\n    enabled: true\n    ttl_seconds: 60\n    max_entries: 10\n")
	srv := &Server{
		Settings:    &config.Settings{NonstreamKeepalive: false, StreamHeartbeatInterval: 15},
		cacheReplay: newCacheReplayRegistry(),
	}
	defer srv.cacheReplay.close()

	var calls atomic.Int32
	gate := make(chan struct{})
	run := func(ctx context.Context) (map[string]any, error) {
		calls.Add(1)
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return map[string]any{
			"candidates": []any{
				map[string]any{
					"content":      map[string]any{"parts": []any{map[string]any{"text": "hello world"}}},
					"finishReason": "STOP",
				},
			},
			"usageMetadata": map[string]any{
				"promptTokenCount":        100,
				"candidatesTokenCount":    12,
				"thoughtsTokenCount":      8,
				"cachedContentTokenCount": 75,
				"totalTokenCount":         120,
			},
		}, nil
	}
	format := func(resp map[string]any) any { return resp }
	spec := cacheReplaySpec{key: "unary-key-123456", model: "gemini-3.8-flash"}

	// 1. First client disconnects before upstream completes.
	tr1 := requestctx.NewTracker(time.Now())
	tr1.SetAccount("acct_replay_1", "Replay Pro", "http://127.0.0.1:7890")
	ctx1, cancel1 := context.WithCancel(requestctx.WithTracker(context.Background(), tr1))
	req1 := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:generateContent", nil).WithContext(ctx1)
	rec1 := httptest.NewRecorder()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		srv.serveUnaryWithCacheReplay(rec1, req1, spec, run, format)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel1()
	<-done1

	// Upstream finishes while nobody is attached.
	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if srv.cacheReplay.stats()["complete_ready"] == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if srv.cacheReplay.stats()["complete_ready"] != 1 {
		t.Fatalf("expected detached unary completion retained, stats=%v", srv.cacheReplay.stats())
	}

	// 2. Reconnect hits cache (0 extra upstream call) and consumes it once.
	tr2 := requestctx.NewTracker(time.Now())
	req2 := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:generateContent", nil)
	req2 = req2.WithContext(requestctx.WithTracker(req2.Context(), tr2))
	rec2 := httptest.NewRecorder()
	srv.serveUnaryWithCacheReplay(rec2, req2, spec, run, format)
	if rec2.Header().Get("X-Cache-Replay") != "hit" || !strings.Contains(rec2.Body.String(), "hello world") {
		t.Fatalf("expected replay hit with body, header=%q body=%q", rec2.Header().Get("X-Cache-Replay"), rec2.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
	snap2 := tr2.Snapshot()
	if snap2.AccountID != "acct_replay_1" || snap2.AccountName != "Replay Pro" || snap2.Proxy != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected unary replay account attribution: id=%q name=%q proxy=%q", snap2.AccountID, snap2.AccountName, snap2.Proxy)
	}
	if snap2.FinishReason != "STOP" || snap2.Usage["prompt_tokens"] != 100 || snap2.Usage["cached_tokens"] != 75 || snap2.Usage["completion_tokens"] != 20 || snap2.Usage["total_tokens"] != 120 {
		t.Fatalf("unexpected unary replay metadata: finish=%q usage=%+v", snap2.FinishReason, snap2.Usage)
	}
	details2, _ := snap2.Usage["completion_tokens_details"].(map[string]any)
	if details2["reasoning_tokens"] != 8 || details2["visible_tokens"] != 12 {
		t.Fatalf("unexpected unary replay completion details: %+v", details2)
	}
	if len(snap2.Events) == 0 || snap2.Events[0].Stage != "cache_replay_hit" {
		t.Fatalf("expected cache_replay_hit event, got %+v", snap2.Events)
	}

	// 3. Subsequent swipe/re-roll misses cache and hits upstream fresh.
	req3 := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:generateContent", nil)
	rec3 := httptest.NewRecorder()
	srv.serveUnaryWithCacheReplay(rec3, req3, spec, run, format)
	if rec3.Header().Get("X-Cache-Replay") != "miss" || calls.Load() != 2 {
		t.Fatalf("expected swipe miss and second upstream call, header=%q calls=%d", rec3.Header().Get("X-Cache-Replay"), calls.Load())
	}

	// 4. Concurrent duplicate requests fire only 1 upstream call.
	specDedup := cacheReplaySpec{key: "dedup-key-123456", model: "gemini-3.8-flash"}
	var dedupCalls atomic.Int32
	dedupGate := make(chan struct{})
	dedupRun := func(ctx context.Context) (map[string]any, error) {
		dedupCalls.Add(1)
		<-dedupGate
		return map[string]any{
			"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "shared"}}}}},
		}, nil
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:generateContent", nil)
			w := httptest.NewRecorder()
			srv.serveUnaryWithCacheReplay(w, r, specDedup, dedupRun, format)
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(dedupGate)
	wg.Wait()
	if got := dedupCalls.Load(); got != 1 {
		t.Fatalf("concurrent duplicate calls = %d, want 1", got)
	}
}

func TestCacheReplayUnarySkipsErrorsAndEmpty(t *testing.T) {
	enableCacheReplayConfig(t, "enhancements:\n  cache_replay:\n    enabled: true\n")
	srv := &Server{
		Settings:    &config.Settings{NonstreamKeepalive: false, StreamHeartbeatInterval: 15},
		cacheReplay: newCacheReplayRegistry(),
	}
	defer srv.cacheReplay.close()

	errRun := func(context.Context) (map[string]any, error) { return nil, domain.TransportErrorf("boom") }
	w1 := httptest.NewRecorder()
	srv.serveUnaryWithCacheReplay(w1, httptest.NewRequest(http.MethodPost, "/v1beta/models/m:generateContent", nil),
		cacheReplaySpec{key: "err-key-1234", model: "m"}, errRun, func(m map[string]any) any { return m })
	if srv.cacheReplay.stats()["complete_ready"] != 0 {
		t.Fatal("error responses must never remain cached")
	}

	emptyRun := func(context.Context) (map[string]any, error) {
		return map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": ""}}}}}}, nil
	}
	w2 := httptest.NewRecorder()
	srv.serveUnaryWithCacheReplay(w2, httptest.NewRequest(http.MethodPost, "/v1beta/models/m:generateContent", nil),
		cacheReplaySpec{key: "empty-key-1234", model: "m"}, emptyRun, func(m map[string]any) any { return m })
	if srv.cacheReplay.stats()["complete_ready"] != 0 {
		t.Fatal("empty candidate responses must never remain cached")
	}
}

func TestCacheReplayStreamBufferOverflowAndOneShot(t *testing.T) {
	enableCacheReplayConfig(t, "enhancements:\n  cache_replay:\n    enabled: true\n    ttl_seconds: 60\n    max_entries: 10\n")
	reg := newCacheReplayRegistry()
	defer reg.close()

	entry, hit := reg.acquireStream("stream-1", "gemini-3.8-flash", config.CacheReplayConfig(), nil)
	if hit || entry == nil {
		t.Fatal("expected initial miss")
	}
	reg.setStreamReady(entry, 0, "", "")
	payload := map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"parts": []any{map[string]any{"text": "hi <tag>"}}},
			"finishReason": "STOP",
		}},
		"usageMetadata": map[string]any{
			"promptTokenCount":        200,
			"candidatesTokenCount":    30,
			"thoughtsTokenCount":      10,
			"cachedContentTokenCount": 150,
			"totalTokenCount":         240,
		},
	}
	chunk, err := formatSSEEventBytes("", payload)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(chunk, []byte("hi <tag>")) {
		t.Fatalf("formatSSEEventBytes HTML-escaped output: %s", chunk)
	}
	if !reg.pushStreamChunk(entry, chunk, "", payload, true, false) {
		t.Fatal("expected pushStreamChunk success")
	}
	prodTr := requestctx.NewTracker(time.Now())
	prodTr.SetAccount("acct_stream_1", "Stream Pro", "http://127.0.0.1:7891")
	reg.captureStreamAttribution(entry, requestctx.WithTracker(context.Background(), prodTr))
	reg.finishStream(entry, false)
	if reg.stats()["stream_ready"] != 1 {
		t.Fatalf("expected 1 ready stream, stats=%v", reg.stats())
	}

	srv := &Server{Settings: &config.Settings{StreamHeartbeatInterval: 15}, cacheReplay: reg}
	tr := requestctx.NewTracker(time.Now())
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent", nil)
	req = req.WithContext(requestctx.WithTracker(req.Context(), tr))
	rec := httptest.NewRecorder()
	srv.serveStreamSubscriber(rec, req, entry, true)
	if rec.Header().Get("X-Cache-Replay") != "hit" || !strings.Contains(rec.Body.String(), "hi <tag>") {
		t.Fatalf("stream replay mismatch: header=%q body=%q", rec.Header().Get("X-Cache-Replay"), rec.Body.String())
	}
	snap := tr.Snapshot()
	if snap.AccountID != "acct_stream_1" || snap.AccountName != "Stream Pro" || snap.Proxy != "http://127.0.0.1:7891" {
		t.Fatalf("unexpected stream replay account attribution: id=%q name=%q proxy=%q", snap.AccountID, snap.AccountName, snap.Proxy)
	}
	if snap.FinishReason != "STOP" || snap.Usage["prompt_tokens"] != 200 || snap.Usage["cached_tokens"] != 150 || snap.Usage["completion_tokens"] != 40 || snap.Usage["total_tokens"] != 240 {
		t.Fatalf("unexpected stream replay metadata: finish=%q usage=%+v", snap.FinishReason, snap.Usage)
	}
	details, _ := snap.Usage["completion_tokens_details"].(map[string]any)
	if details["reasoning_tokens"] != 10 || details["visible_tokens"] != 30 {
		t.Fatalf("unexpected stream replay completion details: %+v", details)
	}
	if reg.stats()["stream_ready"] != 0 {
		t.Fatal("stream replay must be evicted after clean delivery")
	}

	// Verify Claude & Responses SSE usage normalization fallback.
	claudeStart, _ := extractStreamUsageAndFinish(map[string]any{
		"message": map[string]any{"usage": map[string]any{"input_tokens": 80, "output_tokens": 1, "cache_read_input_tokens": 40}},
	})
	claudeDelta, claudeReason := extractStreamUsageAndFinish(map[string]any{
		"delta": map[string]any{"stop_reason": "end_turn"},
		"usage": map[string]any{"output_tokens": 15},
	})
	claudeMerged := mergeReplayUsage(claudeStart, claudeDelta)
	if claudeReason != "end_turn" || claudeMerged["prompt_tokens"] != 80 || claudeMerged["cached_tokens"] != 40 || claudeMerged["completion_tokens"] != 15 {
		t.Fatalf("unexpected claude usage normalization: reason=%q usage=%+v", claudeReason, claudeMerged)
	}
	respUsage, respReason := extractStreamUsageAndFinish(map[string]any{
		"response": map[string]any{
			"status": "completed",
			"usage": map[string]any{
				"input_tokens":          60,
				"output_tokens":         25,
				"total_tokens":          85,
				"input_tokens_details":  map[string]any{"cached_tokens": 30},
				"output_tokens_details": map[string]any{"reasoning_tokens": 5},
			},
		},
	})
	respDetails, _ := respUsage["completion_tokens_details"].(map[string]any)
	if respReason != "completed" || respUsage["prompt_tokens"] != 60 || respUsage["cached_tokens"] != 30 || respUsage["completion_tokens"] != 25 || respDetails["reasoning_tokens"] != 5 {
		t.Fatalf("unexpected responses usage normalization: reason=%q usage=%+v", respReason, respUsage)
	}

	// Overflow evicts entry immediately when no subscribers remain.
	over, _ := reg.acquireStream("stream-over", "m", config.CacheReplayConfig(), nil)
	big := bytes.Repeat([]byte("a"), maxCacheReplayEntryBytes+1)
	if reg.pushStreamChunk(over, big, "", nil, false, false) {
		t.Fatal("expected overflow push with zero subscribers to return false")
	}
	if reg.stats()["stream_active"] != 0 && reg.stats()["stream_ready"] != 0 {
		t.Fatalf("overflowed entry remained in map: %v", reg.stats())
	}
}

func TestEnhancementsEndpointValidationAndConflict(t *testing.T) {
	enableCacheReplayConfig(t, "enhancements:\n  hide_native_thinking:\n    enabled: false\n  cache_replay:\n    enabled: false\n    ttl_seconds: 600\n    max_entries: 20\n")
	srv := &Server{
		Settings:    &config.Settings{AllowNoAuth: true},
		cacheReplay: newCacheReplayRegistry(),
	}
	defer srv.cacheReplay.close()

	// Seed a ready entry to verify disabling cache_replay clears completed entries.
	e, _ := srv.cacheReplay.acquireComplete("k-clear", "m", config.CacheReplayConfig(), nil)
	srv.cacheReplay.finishComplete(e, map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "ok"}}}}}}, nil)
	// Temporarily enable so finishComplete keeps it.
	enableCacheReplayConfig(t, "enhancements:\n  cache_replay:\n    enabled: true\n")
	e2, _ := srv.cacheReplay.acquireComplete("k-clear2", "m", config.CacheReplayConfig(), nil)
	srv.cacheReplay.finishComplete(e2, map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "ok"}}}}}}, nil)
	if srv.cacheReplay.stats()["complete_ready"] != 1 {
		t.Fatalf("expected 1 ready entry before disable, got %v", srv.cacheReplay.stats())
	}

	// GET returns current revision and settings.
	getRec := httptest.NewRecorder()
	srv.handleEnhancements(getRec, httptest.NewRequest(http.MethodGet, "/config/enhancements", nil))
	if getRec.Code != 200 {
		t.Fatalf("GET /config/enhancements = %d: %s", getRec.Code, getRec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	rev := got["yaml_revision"].(string)

	// Invalid TTL returns 400.
	badRec := httptest.NewRecorder()
	srv.handleEnhancements(badRec, httptest.NewRequest(http.MethodPut, "/config/enhancements", strings.NewReader(`{"cache_replay":{"ttl_seconds":5}}`)))
	if badRec.Code != 400 {
		t.Fatalf("bad TTL status = %d, want 400", badRec.Code)
	}

	// Valid PUT updates settings and clears completed replay cache on disable.
	putBody := `{"hide_native_thinking":{"enabled":true},"cache_replay":{"enabled":false,"ttl_seconds":120,"max_entries":10},"base_revision":"` + rev + `"}`
	putRec := httptest.NewRecorder()
	srv.handleEnhancements(putRec, httptest.NewRequest(http.MethodPut, "/config/enhancements", strings.NewReader(putBody)))
	if putRec.Code != 200 {
		t.Fatalf("PUT /config/enhancements = %d: %s", putRec.Code, putRec.Body.String())
	}
	if !config.HideNativeThinking() || config.CacheReplayConfig().Enabled || config.CacheReplayConfig().TTLSeconds != 120 {
		t.Fatalf("unexpected persisted enhancements: hide=%v replay=%+v", config.HideNativeThinking(), config.CacheReplayConfig())
	}
	if srv.cacheReplay.stats()["complete_ready"] != 0 {
		t.Fatal("disabling cache_replay must clear completed entries")
	}

	// Stale base_revision returns 409.
	staleRec := httptest.NewRecorder()
	srv.handleEnhancements(staleRec, httptest.NewRequest(http.MethodPut, "/config/enhancements", strings.NewReader(`{"hide_native_thinking":{"enabled":false},"base_revision":"`+rev+`"}`)))
	if staleRec.Code != 409 {
		t.Fatalf("stale PUT status = %d, want 409", staleRec.Code)
	}
}

func TestDetachedStreamProducerCompletionRemainsReplayable(t *testing.T) {
	enableCacheReplayConfig(t, "enhancements:\n  cache_replay:\n    enabled: true\n    ttl_seconds: 60\n    max_entries: 10\n")
	for _, tc := range []struct {
		name     string
		canceled bool
		want     int
	}{{"completed", false, 1}, {"interrupted", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newCacheReplayRegistry()
			defer reg.close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			entry, _ := reg.acquireStream("detached", "fixture", config.CacheReplayConfig(), cancel)
			reg.setStreamReady(entry, 0, "", "")
			payload := map[string]any{"candidates": []any{map[string]any{
				"content":      map[string]any{"parts": []any{map[string]any{"text": "hello"}}},
				"finishReason": "STOP",
			}}}
			frame, err := formatSSEEventBytes("", payload)
			if err != nil || !reg.pushStreamChunk(entry, frame, "", payload, true, false) {
				t.Fatal("fixture stream did not produce its terminal result")
			}
			if tc.canceled {
				cancel()
			}
			reg.finishStreamProducer(entry, ctx, cancel, false)
			if ctx.Err() == nil || reg.stats()["stream_ready"] != tc.want {
				t.Fatalf("completion should release context and preserve only completed results: ctx=%v stats=%v", ctx.Err(), reg.stats())
			}
		})
	}
}

func TestReplayPruningPreservesActiveAndNewestCompletedEntries(t *testing.T) {
	reg := newCacheReplayRegistry()
	now := time.Unix(1000, 0)
	for key, completed := range map[string]time.Time{
		"active": {}, "newest": now.Add(-time.Second),
		"older": now.Add(-5 * time.Second), "expired": now.Add(-time.Minute),
	} {
		lifetime := replayLifetime{completedAt: completed, ttl: 10 * time.Second}
		reg.streams[key] = &replayStreamEntry{replayLifetime: lifetime, hasContent: true, chunks: []replayChunk{{data: []byte("x")}}}
		reg.complete[key] = &replayCompleteEntry{replayLifetime: lifetime}
	}
	pruneReplayEntries(reg.streams, now, 2)
	pruneReplayEntries(reg.complete, now, 2)
	if len(reg.streams) != 2 || reg.streams["active"] == nil || reg.streams["newest"] == nil ||
		len(reg.complete) != 2 || reg.complete["active"] == nil || reg.complete["newest"] == nil {
		t.Fatalf("expected only active and newest completed: streams=%v complete=%v", reg.streams, reg.complete)
	}
}

func TestReplayMetadataDoesNotLookLikeContentEvent(t *testing.T) {
	reg := newCacheReplayRegistry()
	entry, _ := reg.acquireStream("fixture", "fixture", config.CacheReplaySettings{}, nil)
	payload := map[string]any{
		"type": "response.created", "response": map[string]any{
			"metadata": map[string]any{"note": "event: response.output_text.delta"},
		},
	}
	frame, err := formatSSEEventBytes("response.created", payload)
	if err != nil || !reg.pushStreamChunk(entry, frame, "response.created", payload, false, false) {
		t.Fatalf("recording metadata event failed: %v", err)
	}
	if entry.hasContent {
		t.Fatal("ordinary metadata text was mistaken for an actual content event")
	}
}

func TestEncodedReplayEventsKeepProtocolContentAndOwnership(t *testing.T) {
	for _, tc := range []struct {
		event   string
		payload map[string]any
		content bool
	}{
		{"", map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "hello <&>"}}}}}}, true},
		{"", map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": ""}}}}, false},
		{"", map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"id": "fixture"}}}}}}, true},
		{"message_delta", map[string]any{"usage": map[string]any{"output_tokens": 5}}, false},
		{"content_block_delta", map[string]any{"delta": map[string]any{"thinking": "example"}}, true},
		{"response.output_text.delta", map[string]any{"delta": "hello <&>"}, true},
		{"response.reasoning_summary_text.delta", map[string]any{"delta": "analysis"}, true},
		{"response.created", map[string]any{"response": map[string]any{"metadata": map[string]any{"label": "event: content_block_delta"}}}, false},
	} {
		reg := newCacheReplayRegistry()
		entry, _ := reg.acquireStream("fixture", "fixture", config.CacheReplaySettings{}, nil)
		data, err := formatSSEEventBytes(tc.event, tc.payload)
		if err != nil || !reg.pushStreamChunk(entry, data, tc.event, tc.payload, false, false) {
			t.Fatalf("record %s: %v", tc.event, err)
		}
		if len(entry.chunks) != 1 || entry.hasContent != tc.content ||
			&entry.chunks[0].data[0] != &data[0] || !bytes.HasSuffix(data, []byte("\n\n")) || bytes.Contains(data, []byte(`\u003c`)) {
			t.Fatalf("wrong protocol event %s: %q, content=%t", tc.event, data, entry.hasContent)
		}
	}
}
