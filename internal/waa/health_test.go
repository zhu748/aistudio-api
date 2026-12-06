package waa

import (
	"testing"
	"time"
)

func TestHealthTrackerTripSnapshotsCounters(t *testing.T) {
	t.Setenv("AISTUDIO_SIGNER_CB_MIN_REJECTS", "3")
	t.Setenv("AISTUDIO_SIGNER_CB_MIN_ACCOUNTS", "2")
	t.Setenv("AISTUDIO_SIGNER_CB_WINDOW_S", "0")   // should clamp to >= 1s
	t.Setenv("AISTUDIO_SIGNER_CB_COOLDOWN_S", "0") // should clamp to >= 1s

	ht := NewHealthTracker()
	if ht.window < time.Second || ht.cooldown < time.Second {
		t.Fatalf("expected window and cooldown clamped to >= 1s, got window=%v cooldown=%v", ht.window, ht.cooldown)
	}

	ht.RecordProofRejected("acc1")
	ht.RecordProofRejected("acc1")
	if ht.IsDegraded() {
		t.Fatalf("should not trip before minAccounts=2")
	}
	ht.RecordProofRejected("acc2")
	if !ht.IsDegraded() {
		t.Fatalf("expected breaker to trip after 3 rejects across 2 accounts")
	}

	// Clearing via accepted proof resets degraded state & recent rejects,
	// while lastTrip must retain the snapshotted accounts/rejects counts!
	ht.RecordProofAccepted("acc1")
	if ht.IsDegraded() {
		t.Fatalf("expected breaker cleared after RecordProofAccepted")
	}
	summary := ht.StateSummary()
	if summary["recentRejects"] != 0 {
		t.Fatalf("expected recentRejects=0 after accept, got %v", summary["recentRejects"])
	}
	lastTrip, ok := summary["lastTrip"].(map[string]any)
	if !ok || lastTrip == nil {
		t.Fatalf("expected non-nil lastTrip summary, got %#v", summary["lastTrip"])
	}
	if lastTrip["accountsInvolved"] != 2 || lastTrip["rejects"] != 3 {
		t.Fatalf("lastTrip must preserve trip-time snapshot (2 accounts, 3 rejects), got %#v", lastTrip)
	}
}
