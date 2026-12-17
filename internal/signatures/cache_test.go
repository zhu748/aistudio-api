package signatures

import (
	"encoding/base64"
	"strings"
	"testing"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/logging"
)

func TestSignaturePaddingAllLengthsNoPanic(t *testing.T) {
	for rawLen := 20; rawLen <= 40; rawLen++ {
		raw := []byte(strings.Repeat("a", rawLen))
		std := base64.StdEncoding.EncodeToString(raw)
		unpadded := strings.TrimRight(std, "=")

		if !ValidThoughtSignature(std) {
			t.Fatalf("expected padded len=%d valid", rawLen)
		}
		if !ValidThoughtSignature(unpadded) {
			t.Fatalf("expected unpadded len=%d (mod4=%d) valid", rawLen, len(unpadded)%4)
		}
		if got := CanonicalSignatureText(unpadded); got != std {
			t.Fatalf("len=%d: canonical(%q) = %q, want %q", rawLen, unpadded, got, std)
		}
	}
	if ValidThoughtSignature("short") {
		t.Fatalf("short string should be invalid")
	}
	// len % 4 == 1 cannot be valid base64 and must not panic.
	if ValidThoughtSignature(strings.Repeat("A", 21)) {
		t.Fatalf("len%%4==1 must be invalid")
	}
}

func TestTraceEmitsStructuredSigMeta(t *testing.T) {
	logging.Clear()
	tr := NewTrace("openai")
	tr.SetContext("req_sig_test_1", "gemini-3.7-flash", "acct_1")
	tr.RecordUpstreamInParts([]domain.ResponsePart{{
		FunctionCall:     map[string]any{"call_id": "call_1", "name": "fn"},
		ThoughtSignature: base64.StdEncoding.EncodeToString([]byte("01234567890123456789")),
	}})
	tr.RecordCacheStore(true, false, "saved", "ok")
	tr.EmitInboundLog()

	entries, _ := logging.RecentSnapshot("INFO", 10, "", "desc", "thought_signature", "req_sig_test_1", "gemini-3.7-flash", "acct_1")
	if len(entries) == 0 {
		t.Fatalf("expected thought_signature log entry")
	}
	if entries[0].SigMeta == nil || entries[0].SigMeta["direction"] != "inbound" {
		t.Fatalf("expected structured sig_meta, got %+v", entries[0].SigMeta)
	}
}
