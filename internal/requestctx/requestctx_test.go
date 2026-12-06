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
	ctx = WithProtocol(ctx, "claude")
	ctx = WithTrace(ctx, "trace-sentinel")

	if got := KeyID(ctx); got != "key-from-tracker" {
		t.Fatalf("KeyID fallback = %q", got)
	}
	ctx2 := WithKeyID(ctx, "explicit-key")
	if got := KeyID(ctx2); got != "explicit-key" {
		t.Fatalf("KeyID explicit = %q", got)
	}
	if RequestID(ctx) != "req_123" || Protocol(ctx) != "claude" || Trace(ctx) != "trace-sentinel" {
		t.Fatalf("unexpected context values: id=%q proto=%q trace=%v", RequestID(ctx), Protocol(ctx), Trace(ctx))
	}
}
