package transport

import (
	"testing"
)

func TestWave3TierHeaderOmittedForFreeAndH2PingTelemetry(t *testing.T) {
	for _, tier := range []string{"", "Free", "free", "unknown"} {
		hdrs := DefaultHeaders("0", tier)
		if v, exists := hdrs["X-AIStudio-G1-Tier"]; exists {
			t.Fatalf("expected X-AIStudio-G1-Tier omitted for tier=%q, got %q", tier, v)
		}
	}
	want := map[string]string{
		"Plus":      "TIER0",
		"Pro":       "TIER1",
		"Ultra":     "TIER2",
		"Ultra_20X": "TIER2",
	}
	for tier, exp := range want {
		hdrs := DefaultHeaders("1", tier)
		if hdrs["X-AIStudio-G1-Tier"] != exp || hdrs["X-Goog-AuthUser"] != "1" {
			t.Fatalf("tier=%q headers = %#v, want %q", tier, hdrs, exp)
		}
	}

	beforeFails := h2PingFailures.Load()
	beforeTotal := h2TransportErrors.Load()
	recordH2Error("conn_close_lost_ping")
	st := H2PingStatus()
	if got := st["ping_failures"].(int64); got != beforeFails+1 {
		t.Fatalf("ping_failures = %d, want %d", got, beforeFails+1)
	}
	if got := st["transport_errors"].(int64); got != beforeTotal+1 {
		t.Fatalf("transport_errors = %d, want %d", got, beforeTotal+1)
	}
	if st["last_error"] != "conn_close_lost_ping" {
		t.Fatalf("last_error = %#v, want conn_close_lost_ping", st["last_error"])
	}
}
