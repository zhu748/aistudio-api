package wire

import (
	"reflect"
	"testing"
)

func TestEncodeWireValueNestedStruct(t *testing.T) {
	in := map[string]any{
		"outer": map[string]any{
			"flag": true,
			"num":  float64(42),
			"text": "ok",
		},
		"items": []any{"a", map[string]any{"k": "v"}},
	}
	got := EncodeWireValue(in)
	outerSlot, ok := got.([]any)
	if !ok || len(outerSlot) != 5 {
		t.Fatalf("expected 5-slot JSPB struct wrapper, got %#v", got)
	}
	outerFields, ok := outerSlot[4].([]any)
	if !ok || len(outerFields) != 1 {
		t.Fatalf("expected wrapped struct field list at slot 4, got %#v", outerSlot[4])
	}
	pairs, ok := outerFields[0].([]any)
	if !ok || len(pairs) != 2 {
		t.Fatalf("expected 2 sorted field pairs, got %#v", outerFields[0])
	}
	if pairs[0].([]any)[0] != "items" || pairs[1].([]any)[0] != "outer" {
		t.Fatalf("expected deterministic sorted struct keys, got %#v", pairs)
	}
	nestedVal, ok := pairs[1].([]any)[1].([]any)
	if !ok || len(nestedVal) != 5 {
		t.Fatalf("nested map should be encoded as 5-slot JSPB struct value, got %#v", pairs[1].([]any)[1])
	}
}

func TestIsStandardB64RejectsMalformedPadding(t *testing.T) {
	valid := []string{"AAAA", "YWJj", "YWJjZA==", "YWJjZGU="}
	for _, s := range valid {
		if !isStandardB64(s) {
			t.Errorf("isStandardB64(%q) = false, want true", s)
		}
	}
	invalid := []string{"A===", "AA=A", "===A", "AB=C", "YWJj====", "YWJj!"}
	for _, s := range invalid {
		if isStandardB64(s) {
			t.Errorf("isStandardB64(%q) = true, want false", s)
		}
	}
}

func TestGenerationConfigTypedNilThinkingSlotOmitted(t *testing.T) {
	var nilSlice []any
	gc := &GenerationConfig{}
	gc.Set(GCTemperature, float64(0.5))
	gc.Set(GCThinkingConfig, []any{1, nil, 2})
	gc.Set(GCThinkingConfig, nilSlice)
	if len(gc.Values) > GCThinkingConfig && gc.Values[GCThinkingConfig] != nil {
		t.Fatalf("typed-nil slice in GCThinkingConfig should be cleared, got %#v", gc.Values[GCThinkingConfig])
	}
	if !reflect.DeepEqual(gc.Get(GCTemperature), float64(0.5)) {
		t.Fatalf("expected temperature 0.5 at slot %d, got %#v", GCTemperature, gc.Get(GCTemperature))
	}
}
