package gateway

import (
	"testing"

	"aistudioapi/internal/wire"

	signatures "aistudioapi/internal/signatures"
)

func TestModelTurnWarmReplay(t *testing.T) {
	h := NewModelTurnHistory()
	scope := "test-scope"

	// User turn + assistant response with a signed function call.
	sig := "dGVzdC1zaWduYXR1cmUtdmFsdWUtdGhhdC1pcy1sb25nLWVub3VnaA=="
	userText := "what is the weather?"
	callArgs := map[string]any{"city": "Paris"}

	user := &wire.Content{Role: "user", Parts: []*wire.Part{{Text: &userText}}}
	modelTurn := &wire.Content{Role: "model", Parts: []*wire.Part{{
		FunctionCall: []any{"get_weather", callArgs, "call-1"},
	}}}
	_ = modelTurn

	// First request: no history, prepare returns contents unchanged.
	restored, token, ctx := h.Prepare(scope, []*wire.Content{user}, nil, nil)
	if len(restored) != 1 || token != "" || ctx == nil {
		t.Fatalf("first prepare: restored=%d token=%q ctx=%v", len(restored), token, ctx)
	}

	// Upstream returns a signed function call (wire slot 10 call, slot 14 signature).
	upstreamWire := []any{
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		[]any{"get_weather", []any{[]any{"city", []any{nil, nil, "Paris"}}}, "call-1"},
		nil, nil, nil,
		sig,
	}
	parsed := wire.ParseResponsePart(upstreamWire)
	if parsed.ThoughtSignature != sig {
		t.Fatalf("signature not parsed from wire part: %+v", parsed)
	}
	capture := ctx.Capture()
	capture.Add([][]any{upstreamWire}, "")
	capture.Finish(wire.FinishStop)

	// Second request: the client echoes the model turn WITHOUT a signature.
	echoed := &wire.Content{Role: "user", Parts: []*wire.Part{{Text: &userText}}}
	echoedModel := &wire.Content{Role: "model", Parts: []*wire.Part{{
		FunctionCall: []any{"get_weather", callArgs, "call-1"},
	}}}
	followUp := "thanks"
	follow := &wire.Content{Role: "user", Parts: []*wire.Part{{Text: &followUp}}}

	restored2, _, ctx2 := h.Prepare(scope, []*wire.Content{echoed, echoedModel, follow}, nil, nil)
	if len(restored2) != 3 {
		t.Fatalf("second prepare: expected 3 contents, got %d", len(restored2))
	}
	model := restored2[1]
	if len(model.Parts) == 0 {
		t.Fatal("second prepare returned empty model turn")
	}
	if model.Parts[0].ThoughtSignature != sig {
		t.Fatalf("expected restored signature %q, got %q", sig, model.Parts[0].ThoughtSignature)
	}
	if model.Parts[0].RawWire == nil {
		t.Fatal("expected raw wire replay")
	}
	if ctx2 == nil {
		t.Fatal("expected a capture context for the follow-up turn")
	}
}

func TestModelTurnSkipFillOnUnknownTurn(t *testing.T) {
	h := NewModelTurnHistory()
	scope := "skip-scope"
	userText := "hi"
	echoedSig := "c2lnbmF0dXJlLXZhbHVlLWZyb20tYW5vdGhlci1jbGllbnQtd29ybGQ="
	contents := []*wire.Content{
		{Role: "user", Parts: []*wire.Part{{Text: &userText}}},
		{Role: "model", Parts: []*wire.Part{
			{Text: &userText, ThoughtSignature: echoedSig},
			{FunctionCall: []any{"tool", map[string]any{}, "call-9"}},
		}},
		{Role: "user", Parts: []*wire.Part{{Text: &userText}}},
	}
	restored, _, ctx := h.Prepare(scope, contents, nil, nil)
	if len(restored) != 3 {
		t.Fatalf("expected 3 contents, got %d", len(restored))
	}
	model := restored[1]
	sawSkip := false
	for _, part := range model.Parts {
		if part.FunctionCall != nil && part.ThoughtSignature == signatures.SkipThoughtSignature {
			sawSkip = true
		}
	}
	if !sawSkip {
		t.Fatal("expected SKIP sentinel on unsigned function call in unobserved turn")
	}
	if ctx == nil {
		t.Fatal("expected capture context")
	}
}

func TestSignatureCachePersistence(t *testing.T) {
	path := t.TempDir() + "/tool_signature_cache.json"
	value := "c2lnbmF0dXJlLXZhbHVlLXRoYXQtaXMtdmFsaWQ="
	cache := signatures.NewCache(path)
	cache.Remember("call-1", "tool", map[string]any{"a": "b"}, value)
	cache.Flush()

	reloaded := signatures.NewCache(path)
	if got := reloaded.Lookup("call-1", "tool", map[string]any{"a": "b"}); got != value {
		t.Fatalf("unexpected lookup after reload: %q", got)
	}
	if got := reloaded.Lookup("call-2", "tool", map[string]any{"a": "b"}); got != "" {
		t.Fatalf("unexpected hit for unknown call: %q", got)
	}
}

func TestTurnProofPersistence(t *testing.T) {
	path := t.TempDir() + "/tool_signature_cache.json"
	proof := &signatures.TurnSignatureProof{
		State:      "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Cohort:     "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		Owners:     []string{"1111111111111111111111111111111111111111111111111111111111111111"},
		Signatures: []string{"c2lnbmF0dXJlLXZhbHVlLXRoYXQtaXMtdmFsaWQ="},
	}
	cache := signatures.NewCache(path)
	if !cache.RememberTurn("scope", "turn", proof) {
		t.Fatal("expected first observation to be stored")
	}
	if !cache.RememberTurn("scope", "turn", proof) {
		t.Fatal("identical re-observation must remain stored")
	}
	conflicting := *proof
	conflicting.State = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	if cache.RememberTurn("scope", "turn", &conflicting) {
		t.Fatal("conflicting observation must be withheld")
	}
	// The withheld marker persists: another lookup must not resurrect a proof.
	cache.Flush()
	reloadedConflict := signatures.NewCache(path)
	if found, p := reloadedConflict.LookupTurn("scope", "turn"); found && p != nil {
		t.Fatal("conflict marker lost after reload")
	}
}
