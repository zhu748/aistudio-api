package signatures

import (
	"encoding/base64"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"aistudioapi/internal/domain"
)

func fullInboundTrace() *Trace {
	trace := NewTrace("gemini")
	parts := make([]domain.ResponsePart, maxTraceItems)
	for i := range parts {
		parts[i] = domain.ResponsePart{
			Thought: true, Text: "fixture",
			ThoughtSignature: base64.StdEncoding.EncodeToString([]byte(strconv.Itoa(i))),
		}
	}
	trace.RecordUpstreamInParts(parts)
	return trace
}

func TestTraceCountsContinueAfterSummaryCapacity(t *testing.T) {
	trace := fullInboundTrace()
	before := trace.ToDict()["upstream_in"].(map[string]any)
	trace.RecordUpstreamInParts([]domain.ResponsePart{
		{Text: "fixture", ThoughtSignature: "invalid*"},
		{Thought: true, ThoughtSignature: "QUJD"},
		{Thought: true},
	})
	after := trace.ToDict()["upstream_in"].(map[string]any)
	if after["total_sigs"] != maxTraceItems+2 ||
		!reflect.DeepEqual(after["by_carrier"], map[string]int{"thought": maxTraceItems + 1, "text": 1}) {
		t.Fatalf("incorrect counters at capacity: %v", after)
	}
	if len(before["items"].([]TraceItem)) != maxTraceItems || len(before["fingerprints"].([]string)) != maxFingerprints ||
		!reflect.DeepEqual(before["items"], after["items"]) || !reflect.DeepEqual(before["fingerprints"], after["fingerprints"]) {
		t.Fatal("full diagnostic summaries changed")
	}
}

func BenchmarkCappedInboundTrace(b *testing.B) {
	trace := fullInboundTrace()
	parts := []domain.ResponsePart{{Thought: true, ThoughtSignature: strings.Repeat("QUJD", 4096)}}
	b.ReportAllocs()
	for b.Loop() {
		trace.RecordUpstreamInParts(parts)
	}
}

func TestFullTraceItemsStillCollectNewFingerprintsAndDropCounts(t *testing.T) {
	trace := NewTrace("gemini")
	for range maxTraceItems {
		trace.RecordUpstreamInParts([]domain.ResponsePart{{ThoughtSignature: "QUJD"}})
		trace.RecordClientOutSig("text", "thoughtSignature", "QUJD", "", "")
	}
	trace.RecordUpstreamInParts([]domain.ResponsePart{{ThoughtSignature: "REVG"}})
	trace.RecordClientOutSig("text", "thoughtSignature", "REVG", "", "")
	trace.RecordClientOutDrop("function_call", "REVG", "fixture_reason", "", "")
	got := trace.ToDict()
	for _, key := range []string{"upstream_in", "client_out"} {
		row := got[key].(map[string]any)
		if row["total_sigs"] != maxTraceItems+1 || len(row["items"].([]TraceItem)) != maxTraceItems ||
			!reflect.DeepEqual(row["fingerprints"], []string{SignatureFingerprint("QUJD"), SignatureFingerprint("REVG")}) {
			t.Fatalf("%s cap semantics changed: %v", key, row)
		}
	}
	client := got["client_out"].(map[string]any)
	if client["dropped"] != 1 || !reflect.DeepEqual(client["drop_reasons"], []string{"fixture_reason"}) {
		t.Fatalf("drop accounting stopped at item capacity: %v", client)
	}
}
