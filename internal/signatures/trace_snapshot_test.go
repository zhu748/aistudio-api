package signatures

import (
	"reflect"
	"testing"

	"aistudioapi/internal/wire"
)

func TestTraceSnapshotsDoNotShareLeadCallPointers(t *testing.T) {
	trace := NewTrace("gemini")
	content := []*wire.Content{{Role: "model", Parts: []*wire.Part{
		{FunctionCall: []any{"fixture", map[string]any{}, "call_1"}},
	}}}
	trace.RecordClientContents(content)
	trace.RecordUpstreamOut(content, false)
	first := trace.ToDict()
	for _, section := range []string{"client_in", "upstream_out"} {
		items := first[section].(map[string]any)["items"].([]TraceItem)
		if len(items) != 1 || items[0].LeadCall == nil || !*items[0].LeadCall {
			t.Fatalf("initial %s = %+v", section, items)
		}
		*items[0].LeadCall = false
	}
	second := trace.ToDict()
	for _, section := range []string{"client_in", "upstream_out"} {
		items := second[section].(map[string]any)["items"].([]TraceItem)
		if len(items) != 1 || !*items[0].LeadCall {
			t.Fatalf("%s snapshot contaminated: %+v", section, items)
		}
	}
}

// Content and part nil placeholders are ignored by wire.Encode.
// Observability may not turn them into a panic or a different turn.
func TestOutboundTraceIgnoresOmittedWireParts(t *testing.T) {
	part := &wire.Part{FunctionCall: []any{"fixture", map[string]any{}, "call_1"}}
	clean := NewTrace("gemini")
	clean.RecordUpstreamOut([]*wire.Content{{Role: "model", Parts: []*wire.Part{part}}}, false)
	withHoles := NewTrace("gemini")
	withHoles.RecordUpstreamOut([]*wire.Content{
		nil, {Role: "model", Parts: []*wire.Part{nil, part, nil}}, nil,
	}, false)
	if got, want := withHoles.ToDict(), clean.ToDict(); !reflect.DeepEqual(got, want) {
		t.Fatalf("nil placeholders changed outbound diagnostics: got %v, want %v", got, want)
	}
}
