package signatures

import (
	"encoding/base64"
	"reflect"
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

func TestTraceTurnBoundariesAndRetry(t *testing.T) {
	const sig = "Zml4dHVyZQ=="
	call := func(id, signature string) *wire.Content {
		return &wire.Content{Role: "model", Parts: []*wire.Part{{
			FunctionCall: []any{"lookup", map[string]any{}, id}, ThoughtSignature: signature,
		}}}
	}
	tr := NewTrace("gemini")
	tr.RecordClientContents([]*wire.Content{
		call("a", ""), call("b", sig), {Role: "user"}, call("c", SkipThoughtSignature),
	})
	in := tr.ToDict()["client_in"].(map[string]any)
	items := in["items"].([]TraceItem)
	if in["model_turns"] != 2 || in["fc_unsigned_lead_turns"] != 1 || in["fc_signed"] != 1 ||
		in["fc_missing"] != 1 || in["fc_skip"] != 1 || len(items) != 3 {
		t.Fatalf("client input: %+v", in)
	}
	for i, lead := range []bool{true, false, true} {
		if items[i].LeadCall == nil || *items[i].LeadCall != lead {
			t.Fatalf("unexpected lead flag: %+v", items[i])
		}
	}

	tr.ResetAttempt()
	tr.RecordClientOutSig("function_call", "thoughtSignature", sig, "d", "lookup")
	tr.RecordClientOutDrop("function_call", sig, "unconfirmed_tool_call", "e", "lookup")
	tr.RecordCacheStore(true, true, "stored", "")
	tr.ResetAttempt()
	got := tr.ToDict()
	want := NewTrace("gemini").ToDict()
	want["client_in"], want["attempt"] = in, 2
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("retry must retain only client input and advance attempt: %+v", got)
	}
}
