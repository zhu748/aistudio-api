package requestctx

import (
	"context"
	"testing"
	"time"
)

func TestTrackerAccountFailoverClearsStaleProxy(t *testing.T) {
	tr := NewTracker(time.Now())
	tr.SetAccount("acct-1", "Proxied", "http://proxy.example:8080")
	snap := tr.Snapshot()
	if snap.AccountID != "acct-1" || snap.Proxy != "http://proxy.example:8080" {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}
	// Fail over to a direct account (empty proxy) must clear the old proxy.
	tr.SetAccount("acct-2", "Direct", "")
	snap = tr.Snapshot()
	if snap.AccountID != "acct-2" || snap.AccountName != "Direct" || snap.Proxy != "" {
		t.Fatalf("expected stale proxy cleared on failover, got %+v", snap)
	}
}

func TestContextPropagationAndKeyID(t *testing.T) {
	tr := NewTracker(time.Now())
	tr.SetKeyID("key-from-tracker")
	ctx := WithTracker(context.Background(), tr)
	ctx = WithRequestID(ctx, "req_123")
	ctx = WithTrace(ctx, "trace-sentinel")

	if got := KeyID(ctx); got != "key-from-tracker" {
		t.Fatalf("KeyID fallback = %q", got)
	}
	ctx2 := WithKeyID(ctx, "explicit-key")
	if got := KeyID(ctx2); got != "explicit-key" {
		t.Fatalf("KeyID explicit = %q", got)
	}
	if RequestID(ctx) != "req_123" || GetTracker(ctx) != tr || Trace(ctx) != "trace-sentinel" {
		t.Fatalf("unexpected context values: id=%q tracker=%p trace=%v", RequestID(ctx), GetTracker(ctx), Trace(ctx))
	}
}

func BenchmarkHistoryClassification(b *testing.B) {
	tr := NewTracker(time.Now())
	tr.SetFinishReason("STOP")
	tr.SetUsage(map[string]any{"totalTokenCount": 10})
	tr.MarkFirstByte()
	tr.attempts = make([]AttemptInfo, 2)
	tr.events = make([]Event, 12)
	ctx := WithTracker(b.Context(), tr)
	RecordRequestedParameters(ctx, map[string]any{"temperature": 0.5})
	SetEffectiveParameters(ctx, map[string]any{"temperature": 0.5})
	b.ReportAllocs()
	for b.Loop() {
		if tr.Outcome().FinishReason != "STOP" {
			b.Fatal("lost finish reason")
		}
	}
}

func TestOutcomeMatchesSnapshotAndRemainsIndependent(t *testing.T) {
	tr := NewTracker(time.Now())
	tr.SetFinishReason("STOP")
	tr.SetFailure(429, "limited")
	before := tr.Outcome()
	if before != tr.Snapshot().Outcome || before != (Outcome{FinishReason: "STOP", ErrorCode: 429, Error: "limited"}) {
		t.Fatalf("inconsistent outcome: %+v", before)
	}
	tr.SetError("delivery failed")
	if before.Error != "limited" || tr.Snapshot().Error != "delivery failed" {
		t.Fatal("outcome must be an independent value")
	}
}

func TestTrackerSnapshotDetachesNestedDiagnostics(t *testing.T) {
	tr := NewTracker(time.Now())
	ctx := WithTracker(t.Context(), tr)
	u := map[string]any{"completion_tokens_details": map[string]any{"reasoning_tokens": 2}}
	e := map[string]any{"array": []any{map[string]any{"value": 1}}}
	tr.SetUsage(u)
	SetEffectiveParameters(ctx, e)
	RecordRequestedParameters(ctx, map[string]any{"thinkingConfig": map[string]any{"thinkingBudget": 4}})
	u["completion_tokens_details"].(map[string]any)["reasoning_tokens"] = 3
	e["array"].([]any)[0].(map[string]any)["value"] = 7
	first := tr.Snapshot()
	first.Usage["completion_tokens_details"].(map[string]any)["reasoning_tokens"] = 10
	first.EffectiveParameters["array"].([]any)[0].(map[string]any)["value"] = 9
	first.RequestParameters["thinkingConfig"].(map[string]any)["thinkingBudget"] = 12
	s := tr.Snapshot()
	if s.Usage["completion_tokens_details"].(map[string]any)["reasoning_tokens"] != 2 ||
		s.EffectiveParameters["array"].([]any)[0].(map[string]any)["value"] != 1 ||
		s.RequestParameters["thinkingConfig"].(map[string]any)["thinkingBudget"] != 4 {
		t.Fatalf("tracker's diagnostics were mutated by caller: %+v", s)
	}
}

func TestAttemptKeepsIdentityFromBegin(t *testing.T) {
	tr := NewTracker(time.Now())
	ctx := WithTracker(t.Context(), tr)
	tr.SetAccount("a", "Account A", "http://proxy-a")
	BeginUpstream(ctx)
	tr.MarkUpstreamStatus(200)
	tr.SetAccount("b", "Account B", "")
	EndAttempt(ctx, time.Millisecond, 0, "")
	a := tr.Snapshot().Attempts[0]
	if a.AccountID != "a" || a.Proxy != "http://proxy-a" || a.StatusCode != 200 {
		t.Fatalf("completed attempt was assigned another account: %+v", a)
	}
}

func TestConcurrentDiagnosticSnapshots(t *testing.T) {
	tr := NewTracker(time.Now())
	ctx := WithTracker(t.Context(), tr)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 300 {
			tr.SetUsage(map[string]any{"value": []int{i}})
			SetEffectiveParameters(ctx, map[string]any{"value": []any{i}})
			RecordRequestedParameters(ctx, map[string]any{"temperature": i})
		}
	}()
	for range 300 {
		s := tr.Snapshot()
		if s.Usage != nil {
			s.Usage["value"].([]int)[0] = -1
		}
		if s.EffectiveParameters != nil {
			s.EffectiveParameters["value"].([]any)[0] = -1
		}
		if s.RequestParameters != nil {
			s.RequestParameters["temperature"] = -1
		}
	}
	<-done
	last := tr.Snapshot()
	if last.Usage["value"].([]int)[0] != 299 || last.EffectiveParameters["value"].([]any)[0] != 299 || last.RequestParameters["temperature"] != 299 {
		t.Fatal("snapshot mutation leaked into tracker")
	}
}
