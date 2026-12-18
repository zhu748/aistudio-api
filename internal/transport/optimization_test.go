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
		"Pro_Trial": "TIER1",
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
	if got := NormalizeBenefitTier("trialpro"); got != "Pro_Trial" {
		t.Fatalf("NormalizeBenefitTier(trialpro) = %q, want Pro_Trial", got)
	}
	details := ParseBenefitTierDetails(")]}'\n[1,null,1]")
	if details.Tier != "Pro" || details.IsTrial || details.Flag1 != nil || details.Flag2 != float64(1) {
		t.Fatalf("ParseBenefitTierDetails([1,null,1]) = %#v, want Tier=Pro IsTrial=false", details)
	}
	for _, body := range []string{")]}'\n[1,null,0]", "[1,null,false]"} {
		trial := ParseBenefitTierDetails(body)
		if trial.Tier != "Pro_Trial" || !trial.IsTrial {
			t.Fatalf("ParseBenefitTierDetails(%q) = %#v, want Tier=Pro_Trial IsTrial=true", body, trial)
		}
		if got := ParseBenefitTierResponse(body); got != "Pro_Trial" {
			t.Fatalf("ParseBenefitTierResponse(%q) = %q, want Pro_Trial", body, got)
		}
	}
	if got := ParseBenefitTierResponse("[1]"); got != "Pro" {
		t.Fatalf("ParseBenefitTierResponse([1]) = %q, want Pro", got)
	}
	ultraTrial := ParseBenefitTierDetails("[2,null,0]")
	if ultraTrial.Tier != "Ultra" || !ultraTrial.IsTrial {
		t.Fatalf("ParseBenefitTierDetails([2,null,0]) = %#v, want Tier=Ultra IsTrial=true", ultraTrial)
	}
	// Verify static ext-519733851 fallback matches 2026-12 field 14 = 1.
	if got := DefaultHeaders("0", "Pro")["X-Goog-Ext-519733851-Bin"]; got != "CAASAUIwATgEQABQBFgDYgJVU3ABeAGQAQCYAQE=" {
		t.Fatalf("US ext-519733851 = %q, want CAASAUIwATgEQABQBFgDYgJVU3ABeAGQAQCYAQE=", got)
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
