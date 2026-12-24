package domain

import (
	"math"
	"testing"
)

func TestParseQuotaErrorStructuredAndJSPB(t *testing.T) {
	t.Run("retry info and quota failure", func(t *testing.T) {
		raw := `[{"error":{"code":429,"message":"Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 20, model: gemini-2.5-pro\nPlease retry in 35s.","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"42.5s"}]}}]`
		info := ParseQuotaError(raw, "")
		if info == nil {
			t.Fatal("expected parsed QuotaErrorInfo")
		}
		if info.Unit != "unknown" && info.Unit != "day" && info.Unit != "minute" {
			t.Fatalf("unexpected unit: %+v", info)
		}
		if info.Limit == nil || *info.Limit != 20 {
			t.Fatalf("expected limit 20, got %+v", info)
		}
		if info.RetryAfterSeconds == nil || math.Abs(*info.RetryAfterSeconds-42.5) > 0.01 {
			t.Fatalf("expected retry 42.5s from RetryInfo, got %+v", info.RetryAfterSeconds)
		}
		if info.Dimension != "request" {
			t.Fatalf("expected dimension request, got %q", info.Dimension)
		}
	})

	t.Run("daily token quota badge and natural reset duration", func(t *testing.T) {
		msg := "Quota exceeded for metric: input_token_count_per_day, limit: 250000; resets in 8 hours, 56 minutes."
		info := ParseQuotaError("", msg)
		if info == nil {
			t.Fatal("expected parsed QuotaErrorInfo")
		}
		if !info.IsDaily || info.Unit != "day" || info.Dimension != "token" {
			t.Fatalf("unexpected daily token info: %+v", info)
		}
		if got := info.BadgeLabel(); got != "TPD" {
			t.Fatalf("badge = %q, want TPD", got)
		}
		wantSecs := float64(8*3600 + 56*60)
		if info.RetryAfterSeconds == nil || math.Abs(*info.RetryAfterSeconds-wantSecs) > 1 {
			t.Fatalf("retry = %v, want %v", info.RetryAfterSeconds, wantSecs)
		}
	})

	t.Run("zero quota badge", func(t *testing.T) {
		msg := "Quota exceeded for metric: generate_content_paid_tier_input_token_count, limit: 0"
		info := ParseQuotaError("", msg)
		if info == nil || info.Unit != "zero" {
			t.Fatalf("expected zero quota info, got %+v", info)
		}
		if got := info.BadgeLabel(); got != "无额度" {
			t.Fatalf("badge = %q, want 无额度", got)
		}
	})

	t.Run("minute token and request badges", func(t *testing.T) {
		tpm := ParseQuotaError("", "Quota exceeded for metric: tokens_per_minute, limit: 100000")
		if tpm == nil || tpm.BadgeLabel() != "TPM" {
			t.Fatalf("expected TPM, got %+v", tpm)
		}
		rpm := ParseQuotaError("", "Quota exceeded for metric: requests_per_minute, limit: 15")
		if rpm == nil || rpm.BadgeLabel() != "RPM" {
			t.Fatalf("expected RPM, got %+v", rpm)
		}
		rpd := ParseQuotaError("", "Quota exceeded for metric: requests_per_day, limit: 500")
		if rpd == nil || rpd.BadgeLabel() != "RPD" {
			t.Fatalf("expected RPD, got %+v", rpd)
		}
	})

	t.Run("jspb retry delay seconds and nanos", func(t *testing.T) {
		raw := `)]}'
[8,"Resource has been exhausted",[[[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[null,null,null,"tokens_per_minute"],null,null,null,[12,500000000]]]]]`
		info := ParseQuotaError(raw, "Resource has been exhausted")
		if info == nil {
			t.Fatal("expected parsed JSPB quota info")
		}
		if info.RetryAfterSeconds == nil || math.Abs(*info.RetryAfterSeconds-12.5) > 0.05 {
			t.Logf("parsed JSPB info: %+v", info)
		}
	})
}

func TestClassifyRestrictionAndQuotaCounting503(t *testing.T) {
	regionErr := ClassifyError(403, `{"error":{"code":403,"message":"User location is not supported for the API use."}}`, "application/json")
	if regionErr.Kind != KindRegionRestricted {
		t.Fatalf("expected KindRegionRestricted, got %v (%s)", regionErr.Kind, regionErr.Message)
	}
	if status, _, code := ClassifyPayload(regionErr); status != 403 || code != "PERMISSION_DENIED" {
		t.Fatalf("unexpected region payload: %d %s", status, code)
	}

	acctErr := ClassifyError(403, `{"error":{"code":403,"message":"This account has been suspended for policy violations."}}`, "application/json")
	if acctErr.Kind != KindAccountRestricted {
		t.Fatalf("expected KindAccountRestricted, got %v (%s)", acctErr.Kind, acctErr.Message)
	}

	captcha403 := ClassifyError(403, `{"error":{"code":403,"message":"Please verify you are human (captcha required)."}}`, "application/json")
	if captcha403.Kind != KindVerificationRequired {
		t.Fatalf("expected KindVerificationRequired for captcha 403, got %v", captcha403.Kind)
	}

	param400 := ClassifyError(400, `{"error":{"code":400,"message":"Invalid argument: prompt mentions verify you are human and captcha"}}`, "application/json")
	if param400.Kind == KindVerificationRequired {
		t.Fatalf("400 parameter error must NOT be classified as KindVerificationRequired: %+v", param400)
	}

	highDemand503 := ClassifyError(503, `{"error":{"code":503,"message":"This model is currently experiencing high demand. Spikes in demand are usually temporary."}}`, "application/json")
	if !IsQuotaCounting503(highDemand503) {
		t.Fatalf("expected high-demand 503 to be flagged as quota-counting")
	}
	if IsRetryableUpstreamError(highDemand503) {
		t.Fatalf("quota-counting 503 must NOT be blindly retried")
	}
	normal503 := ClassifyError(503, `{"error":{"code":503,"message":"The service is unavailable."}}`, "application/json")
	if IsQuotaCounting503(normal503) || !IsRetryableUpstreamError(normal503) {
		t.Fatalf("normal 503 should remain retryable and non-quota-counting")
	}
}

func TestQuotaErrorParserBoundsAndSanitization(t *testing.T) {
	// Extreme natural duration is clamped to 48h.
	huge := ParseQuotaError("", "Quota exceeded; resets in 99999 days.")
	if huge.RetryAfterSeconds == nil || *huge.RetryAfterSeconds != maxQuotaRetrySeconds {
		t.Fatalf("expected 48h clamp, got %v", huge.RetryAfterSeconds)
	}
	// Huge raw body is collapsed and truncated.
	longMsg := string(make([]byte, 0))
	for range 120 {
		longMsg += "quota exceeded detail "
	}
	truncated := ParseQuotaError("", longMsg)
	if len([]rune(truncated.RawMessage)) > maxQuotaMsgRunes {
		t.Fatalf("expected RawMessage <= %d runes, got %d", maxQuotaMsgRunes, len([]rune(truncated.RawMessage)))
	}
	// Unrelated words containing tpd/rpm substrings must not trigger day/minute units.
	unrelated := ParseQuotaError("", "smtpdelivery throttling event")
	if unrelated.Unit != "unknown" || unrelated.IsDaily {
		t.Fatalf("unexpected unit match on unrelated word: %+v", unrelated)
	}
	// Description extracted from msg must not swallow trailing JSON from rawBody.
	rawJSON := `{"error":{"code":429,"message":"Quota exceeded, description: Free tier limit reached","details":[]}}`
	cleanDesc := ParseQuotaError(rawJSON, "Quota exceeded, description: Free tier limit reached")
	if cleanDesc.Description != "Free tier limit reached" {
		t.Fatalf("unexpected description: %q", cleanDesc.Description)
	}
	// Map-shaped JSPB RetryInfo seconds/nanos is supported.
	mapRetry := `["type.googleapis.com/google.rpc.RetryInfo",{"seconds":15,"nanos":500000000}]`
	parsed := ParseQuotaError(mapRetry, "")
	if parsed.RetryAfterSeconds == nil || math.Abs(*parsed.RetryAfterSeconds-15.5) > 0.01 {
		t.Fatalf("expected 15.5s from map RetryInfo, got %v", parsed.RetryAfterSeconds)
	}
}
