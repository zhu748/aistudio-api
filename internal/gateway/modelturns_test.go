package gateway

import (
	"fmt"
	"slices"
	"strings"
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

// Cache one thought and echo it with different boundaries. The digest must
// cover exactly the same bytes, but a hit restores the original boundaries.
func warmThoughtHistory(scope string, fragments []string) func() ([]*wire.Content, string, *ModelTurnContext) {
	h := NewModelTurnHistory()
	ask, answer, follow := "first", "answer", "more"
	user := &wire.Content{Role: "user", Parts: []*wire.Part{{Text: &ask}}}
	_, _, ctx := h.Prepare(scope, []*wire.Content{user}, nil, nil)
	full := strings.Join(fragments, "")
	capture := ctx.Capture()
	capture.Add(partsToWires([]*wire.Part{{Thought: true, Text: &full}, {Text: &answer}}), "")
	capture.Finish(wire.FinishStop)
	model := &wire.Content{Role: "model"}
	for i := range fragments {
		model.Parts = append(model.Parts, &wire.Part{Thought: true, Text: &fragments[i]})
	}
	model.Parts = append(model.Parts, &wire.Part{Text: &answer})
	history := []*wire.Content{user, model, {Role: "user", Parts: []*wire.Part{{Text: &follow}}}}
	return func() ([]*wire.Content, string, *ModelTurnContext) {
		return h.Prepare(scope, history, nil, nil)
	}
}

func TestModelTurnFragmentedThoughtReplay(t *testing.T) {
	fragments := []string{"甲", "\n", "", "e", "\u0301", "乙 "}
	replay := warmThoughtHistory(t.Name(), fragments)
	for _, middle := range []string{"e", "E", "e"} {
		fragments[3] = middle
		got, _, ctx := replay()
		parts := got[1].Parts
		if middle == "E" {
			if ctx != nil || len(parts) != len(fragments)+1 || parts[0].RawWire != nil || *parts[3].Text != "E" {
				t.Fatalf("changed thought must not restore cached turn: %#v", parts)
			}
		} else if ctx == nil || len(parts) != 2 || parts[0].RawWire == nil || !parts[0].Thought || *parts[0].Text != "甲\ne\u0301乙 " || *parts[1].Text != "answer" {
			t.Fatalf("original parts not restored: %#v", parts)
		}
	}
}

func BenchmarkModelTurnFragmentedThoughtReplay(b *testing.B) {
	for _, n := range []int{1, 32, 256, 1024} {
		b.Run(fmt.Sprintf("%dx256", n), func(b *testing.B) {
			fragments := make([]string, n)
			for i := range fragments {
				fragments[i] = strings.Repeat("x", 256)
			}
			replay := warmThoughtHistory(b.Name(), fragments)
			b.ReportAllocs()
			for b.Loop() {
				got, _, ctx := replay()
				if ctx == nil || len(got[1].Parts) != 2 || got[1].Parts[0].RawWire == nil {
					b.Fatal("expected warm replay")
				}
			}
		})
	}
}

func TestModelTurnResultDigestOrder(t *testing.T) {
	owners := buildResultOwners([]*wire.Part{
		{FunctionCall: []any{"lookup", nil, "a"}},
		{FunctionCall: []any{"lookup", nil, "b"}},
		{FunctionCall: []any{"lookup", nil, "c"}},
	})
	result := func(name, id string) digestInput {
		return newDigestInput(&wire.Part{FunctionResponse: []any{name, map[string]any{"value": id}, id}})
	}
	a, b, c := result("lookup", "a"), result("lookup", "b"), result("lookup", "c")
	item := func(id string, index int) []any {
		return []any{"result", "lookup", map[string]any{"value": id}, []any{"call", index}}
	}
	first, second, third := item("a", 0), item("b", 1), item("c", 2)
	text := "more"
	for _, tc := range []struct {
		name  string
		parts []digestInput
		want  []any
	}{
		{"complete", []digestInput{c, a, b}, []any{first, second, third}},
		{"partial", []digestInput{c, a}, []any{third, first}},
		{"duplicate", []digestInput{c, a, c}, []any{third, first, third}},
		{"mixed", []digestInput{c, a, newDigestInput(&wire.Part{Text: &text}), b},
			[]any{third, first, []any{"text", text}, second}},
		{"wrong name", []digestInput{c, a, result("other", "b")},
			[]any{third, first, []any{"result", "other", map[string]any{"value": "b"}, []any{"unbound", "b"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := "previous"
			current, old := digestVisible("current", false, tc.parts, owners, &legacy)
			if current != signatures.Hash([]any{"current", false, tc.want}) ||
				old == nil || *old != signatures.Hash([]any{legacy, false, tc.want}) {
				t.Fatal("unexpected result order or binding in history digest")
			}
		})
	}
}

// Completing a tool batch in a different order should hit the same cache
// entry without reordering the user turn sent to the model.
func TestModelTurnResultReplayOrder(t *testing.T) {
	h := NewModelTurnHistory()
	calls := &wire.Content{Role: "model", Parts: []*wire.Part{
		{FunctionCall: []any{"lookup", nil, "a"}},
		{FunctionCall: []any{"lookup", nil, "b"}},
	}}
	a := &wire.Part{FunctionResponse: []any{"lookup", map[string]any{"value": "first"}, "a"}}
	b := &wire.Part{FunctionResponse: []any{"lookup", map[string]any{"value": "second"}, "b"}}
	inOrder := &wire.Content{Role: "user", Parts: []*wire.Part{a, b}}
	_, _, ctx := h.Prepare(t.Name(), []*wire.Content{calls, inOrder}, nil, nil)
	answer, next := "answer", "next"
	echo := &wire.Content{Role: "model", Parts: []*wire.Part{{Text: &answer}}}
	follow := &wire.Content{Role: "user", Parts: []*wire.Part{{Text: &next}}}
	const token = "v1_abcdefghijklmnop"
	h.Store(ctx, partsToWires(echo.Parts), token)

	reversed := &wire.Content{Role: "user", Parts: []*wire.Part{b, a}}
	out, got, _ := h.Prepare(t.Name(), []*wire.Content{calls, reversed, echo, follow}, nil, nil)
	if got != token || len(out) != 4 || out[2].Parts[0].RawWire == nil {
		t.Fatal("expected the same cached answer and continuation")
	}
	for _, turn := range []*wire.Content{reversed, out[1]} {
		if len(turn.Parts) != 2 || turn.Parts[0].FunctionResponse[2] != "b" || turn.Parts[1].FunctionResponse[2] != "a" {
			t.Fatal("digest sorting changed the input or outgoing result order")
		}
	}
}

// Measure the visible history digest, excluding parsing and owner lookup setup.
func BenchmarkModelTurnResultDigest(b *testing.B) {
	for _, n := range []int{1, 8, 64, 512, 2048} {
		calls := make([]*wire.Part, n)
		results := make([]digestInput, n)
		for i := range n {
			id := fmt.Sprintf("id-%d", i)
			calls[i] = &wire.Part{FunctionCall: []any{"lookup", nil, id}}
			results[i] = newDigestInput(&wire.Part{FunctionResponse: []any{"lookup", map[string]any{"value": i}, id}})
		}
		owners := buildResultOwners(calls)
		for _, order := range []string{"ordered", "reversed"} {
			if order == "reversed" {
				slices.Reverse(results)
			}
			b.Run(fmt.Sprintf("%s/%d", order, n), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					digestVisible("", false, results, owners, nil)
				}
			})
		}
	}
}

func TestExplicitOwnersMatchFallbackAndDiagnostics(t *testing.T) {
	sig := "c2lnbmF0dXJlLWZvci1leHBsaWNpdC1vd25lci1yZWdyZXNzaW9uLXRlc3Q="
	otherSig := "b3RoZXItc2lnbmF0dXJlLXRoYXQtaXMtbm90LWluLXNhdmVkLXR1cm4="

	// 1. Upstream functionCall with extra raw[3:] metadata echoed as standard Gemini JSON.
	h := NewModelTurnHistory()
	ask, follow := "run tool", "done"
	user := &wire.Content{Role: "user", Parts: []*wire.Part{{Text: &ask}}}
	_, _, ctx := h.Prepare("scope-extra", []*wire.Content{user}, nil, nil)
	upstreamFC := []any{
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		[]any{"read", []any{[]any{"path", []any{nil, nil, "secret-path.txt"}}}, "call-1", "upstream-extra-meta"},
		nil, nil, nil,
		sig,
	}
	h.Store(ctx, [][]any{upstreamFC}, "v1_continuationtoken1234")
	echoedModel := &wire.Content{Role: "model", Parts: []*wire.Part{{
		FunctionCall:     []any{"read", map[string]any{"path": "secret-path.txt"}, "call-1"},
		ThoughtSignature: sig,
	}}}
	tr := signatures.NewTrace("gemini")
	restored, token, ctx2 := h.Prepare("scope-extra", []*wire.Content{
		user, echoedModel, {Role: "user", Parts: []*wire.Part{{Text: &follow}}},
	}, nil, tr)
	if ctx2 == nil || token != "v1_continuationtoken1234" || len(restored[1].Parts) != 1 || restored[1].Parts[0].RawWire == nil {
		t.Fatalf("expected warm hit despite raw[3:] metadata: ctx=%v token=%q", ctx2, token)
	}
	if len(tr.ReplayItems) != 1 || tr.ReplayItems[0].Action != "warm_hit" || tr.ReplayItems[0].Detail != "json_carrier_normalized" {
		t.Fatalf("unexpected replay trace for normalized FC warm hit: %+v", tr.ReplayItems)
	}

	// 2. Upstream standalone empty text carrier vs client JSON omitting "text":"" and trailing whitespace.
	h2 := NewModelTurnHistory()
	_, _, ctx = h2.Prepare("scope-text", []*wire.Content{user}, nil, nil)
	textWithNL := "hello world\n"
	upstreamText := (&wire.Part{Text: &textWithNL, ThoughtSignature: sig}).ToWire()
	h2.Store(ctx, [][]any{upstreamText}, "")
	trimmedText := "hello world"
	trText := signatures.NewTrace("gemini")
	_, _, ctxText := h2.Prepare("scope-text", []*wire.Content{
		user,
		{Role: "model", Parts: []*wire.Part{{Text: &trimmedText, ThoughtSignature: sig}}},
		{Role: "user", Parts: []*wire.Part{{Text: &follow}}},
	}, nil, trText)
	if ctxText == nil || len(trText.ReplayItems) != 1 || trText.ReplayItems[0].Action != "warm_hit" {
		t.Fatalf("expected warm hit for trimmed text carrier: ctx=%v items=%+v", ctxText, trText.ReplayItems)
	}

	// 3. Upstream tail_empty with TextPresent=true vs echoed part with Text=nil.
	empty := ""
	savedTail := [][]any{(&wire.Part{Text: &empty, ThoughtSignature: sig}).ToWire()}
	ok, normalized, detail := explicitOwnersMatch([]*wire.Part{{ThoughtSignature: sig}}, savedTail)
	if !ok || !normalized || detail != "" {
		t.Fatalf("expected absent-vs-empty tail match: ok=%t normalized=%t detail=%q", ok, normalized, detail)
	}

	// 4. Genuine mismatches MUST still be rejected with zero-secret diagnostic detail.
	secretText := "top-secret-prompt-text"
	secretArgs := map[string]any{"secret_key": "super-secret-value"}
	savedMulti := [][]any{
		(&wire.Part{FunctionCall: []any{"private_tool_alpha", secretArgs, "c1"}, ThoughtSignature: sig}).ToWire(),
		(&wire.Part{FunctionCall: []any{"private_tool_beta", map[string]any{}, "c2"}}).ToWire(),
	}
	for _, tc := range []struct {
		name       string
		parts      []*wire.Part
		wantPrefix string
	}{
		{"unknown sig", []*wire.Part{{FunctionCall: []any{"private_tool_alpha", secretArgs, "c1"}, ThoughtSignature: otherSig}}, "sig_not_in_saved("},
		{"moved to text", []*wire.Part{{Text: &secretText, ThoughtSignature: sig}}, "carrier_mismatch("},
		{"moved ordinal", []*wire.Part{
			{FunctionCall: []any{"private_tool_alpha", secretArgs, "c1"}},
			{FunctionCall: []any{"private_tool_beta", map[string]any{}, "c2"}, ThoughtSignature: sig},
		}, "ordinal_mismatch("},
		{"modified args", []*wire.Part{
			{FunctionCall: []any{"private_tool_alpha", map[string]any{"secret_key": "tampered"}, "c1"}, ThoughtSignature: sig},
		}, "tool_args_mismatch("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, _, detail := explicitOwnersMatch(tc.parts, savedMulti)
			if ok || !strings.HasPrefix(detail, tc.wantPrefix) {
				t.Fatalf("got ok=%t detail=%q, want rejected prefix %q", ok, detail, tc.wantPrefix)
			}
			for _, forbidden := range []string{secretText, "super-secret-value", "tampered", sig, otherSig, "private_tool_alpha"} {
				if strings.Contains(detail, forbidden) {
					t.Fatalf("diagnostic detail leaked sensitive content %q: %q", forbidden, detail)
				}
			}
		})
	}

	// 5. Real text modification stays rejected.
	otherText := "goodbye world"
	ok, _, detail = explicitOwnersMatch([]*wire.Part{{Text: &otherText, ThoughtSignature: sig}}, [][]any{upstreamText})
	if ok || !strings.HasPrefix(detail, "text_mismatch(") || strings.Contains(detail, otherText) {
		t.Fatalf("expected text_mismatch without leaked text, got ok=%t detail=%q", ok, detail)
	}
}

func TestExplicitSigUnobservedLogsForwardedNative(t *testing.T) {
	h := NewModelTurnHistory()
	sig := "c2lnbmF0dXJlLXZhbHVlLWZyb20tbmF0aXZlLWdlbWluaS1jbGllbnQ="
	ask, follow := "hi", "next"
	tr := signatures.NewTrace("gemini")
	restored, _, ctx := h.Prepare("unobserved-scope", []*wire.Content{
		{Role: "user", Parts: []*wire.Part{{Text: &ask}}},
		{Role: "model", Parts: []*wire.Part{{FunctionCall: []any{"read", map[string]any{}, "c1"}, ThoughtSignature: sig}}},
		{Role: "user", Parts: []*wire.Part{{Text: &follow}}},
	}, nil, tr)
	if ctx == nil || restored[1].Parts[0].ThoughtSignature != sig {
		t.Fatalf("expected native signature preserved: ctx=%v sig=%q", ctx, restored[1].Parts[0].ThoughtSignature)
	}
	if len(tr.ReplayItems) != 1 || tr.ReplayItems[0].Reason != "explicit_sig_unobserved" || tr.ReplayItems[0].Detail != "forwarded_native" {
		t.Fatalf("unexpected replay item: %+v", tr.ReplayItems)
	}
}
