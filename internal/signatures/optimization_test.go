package signatures

import (
	"encoding/base64"
	"strings"
	"testing"

	"aistudioapi/internal/wire"
)

func TestWave3DSignatureTraceInboundSourcesSkipFillAndOrphan(t *testing.T) {
	tr := NewTrace("openai")
	sigA := base64.StdEncoding.EncodeToString([]byte("signed-thought-alpha"))
	sigB := base64.StdEncoding.EncodeToString([]byte("signed-fc-beta"))

	hmm := "hmm"
	thoughtPart := &wire.Part{Text: &hmm, Thought: true, ThoughtSignature: sigA}
	fcPart := &wire.Part{FunctionCall: []any{"search", map[string]any{"q": "go"}, "call_1"}, ThoughtSignature: sigB}

	tr.TagInboundSource(thoughtPart, "client_reasoning_details")
	if got := tr.LookupInboundSource(thoughtPart); got != "client_reasoning_details" {
		t.Fatalf("LookupInboundSource(tagged) = %q, want client_reasoning_details", got)
	}
	if got := tr.LookupInboundSource(fcPart); got != "client_openai" {
		t.Fatalf("LookupInboundSource(untagged) = %q, want client_openai", got)
	}

	tr.RecordClientContents([]*wire.Content{
		{Role: "model", Parts: []*wire.Part{thoughtPart, fcPart}},
	})
	if len(tr.ClientSources) != 2 || tr.ClientSources[0] != "client_reasoning_details" || tr.ClientSources[1] != "client_openai" {
		t.Fatalf("ClientSources = %v, want [client_reasoning_details client_openai]", tr.ClientSources)
	}

	tr.ClearInboundSources()
	if got := tr.LookupInboundSource(thoughtPart); got != "client_openai" {
		t.Fatalf("after ClearInboundSources lookup = %q, want client_openai", got)
	}

	// Verify skip_fill accumulates across turns even when restoredSigs == 0.
	tr.RecordReplayTurn(1, "skip_fill", "unobserved_thought", 2, 0, false)
	tr.RecordReplayTurn(2, "skip_fill", "unobserved_thought", 1, 0, false)
	tr.RecordReplayTurn(3, "skip_fill", "external_signature_migrated", 3, 2, false)
	tr.RecordReplayTurn(4, "skip_fill", "no_fc", 0, 0, false)
	if tr.SkipFills != 4 {
		t.Fatalf("SkipFills = %d, want 4", tr.SkipFills)
	}
	if tr.Misses != 1 {
		t.Fatalf("Misses = %d, want 1", tr.Misses)
	}

	// Verify orphan tool result recording.
	tr.RecordClientOrphanResult("call_orphan", "lookup", 42)
	if tr.ClientOrphanResults != 1 {
		t.Fatalf("ClientOrphanResults = %d, want 1", tr.ClientOrphanResults)
	}
	last := tr.ClientInItems[len(tr.ClientInItems)-1]
	if last.Carrier != "tool_result" || last.Kind != "orphan" || last.CallID != "call_orphan" || !strings.Contains(last.Note, "42 字") {
		t.Fatalf("unexpected orphan TraceItem: %+v", last)
	}
	if !tr.HasData() {
		t.Fatalf("expected HasData() == true after recording orphan result")
	}
}
