package application

import (
	"strings"
	"testing"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

func TestContentDecoderFragments(t *testing.T) {
	d := &ContentDecoder{}
	var got strings.Builder
	fragments := []string{
		"{\"content\": \"Hello",
		" wor",
		"ld!\\n",
		"\"}",
	}
	for _, fragment := range fragments {
		got.WriteString(d.Feed(fragment, maxContentDecoderDepth))
	}
	if !d.Valid() {
		t.Fatalf("decoder not valid: complete=%v found=%v closed=%v invalid=%v", d.complete, d.found, d.closedContent, d.invalid)
	}
	if got.String() != "Hello world!\n" {
		t.Fatalf("unexpected content: %q", got.String())
	}
}

func TestContentDecoderUnicodeEscapeAndSurrogates(t *testing.T) {
	d := &ContentDecoder{}
	out := d.Feed("{\"content\": \"é 😀\"}", maxContentDecoderDepth)
	if !d.Valid() {
		t.Fatalf("decoder not valid")
	}
	if out != "é 😀" {
		t.Fatalf("unexpected content: %q", out)
	}
}

func TestContentDecoderRejectsGarbage(t *testing.T) {
	d := &ContentDecoder{}
	d.Feed("{\"other\": 1, \"content\": ", maxContentDecoderDepth)
	out := d.Feed(`not-json`, maxContentDecoderDepth)
	if !d.invalid {
		t.Fatal("expected invalid after garbage")
	}
	if out != "" {
		t.Fatalf("unexpected delta: %q", out)
	}
}

func TestContentDecoderSplitTokens(t *testing.T) {
	numbers := `[0,7,-0,42,-1.20E+9,5e-2,` + strings.Repeat("8", 128) + `]`
	raw := `{"contentX":"skip","other":[true,false,null,{"content":"nested"},` + numbers +
		`],"cont\u0065nt":"hi\n\uD83D\uDE00","n":1e9999}`
	for cut := 0; cut <= len(raw); cut++ {
		var d ContentDecoder
		got := d.Feed(raw[:cut], 64) + d.Feed(raw[cut:], 64)
		if !d.Valid() || got != "hi\n😀" {
			t.Fatalf("split %d: valid=%v, got %q", cut, d.Valid(), got)
		}
	}
}

func TestContentDecoderRejectsBadTokens(t *testing.T) {
	for _, token := range []string{"-", "00", "-01", "1.", "1.e2", "1e+", "2E-", "1-2", "tru", "falsee", "nulL", strings.Repeat("8", 129)} {
		var d ContentDecoder
		raw := `{"other":` + token + `,"content":"skip"}`
		for i := 0; i < len(raw); i++ {
			if got := d.Feed(raw[i:i+1], 64); got != "" {
				t.Fatalf("%q emitted %q", token, got)
			}
		}
		if !d.invalid || d.Valid() {
			t.Errorf("accepted %q", token)
		}
	}
}

func TestStreamRestoreMalformedTail(t *testing.T) {
	for _, tail := range []string{`,"n":01}`, `,"n":1e`, `,"v":tru}`, `,"cont\u0065nt":"twice"}`, `}{}`} {
		stream := NewAntiTruncationStream(&AntiTruncationContext{Active: true, ToolName: "router_emit"})
		feed := func(raw string) []OutPart {
			return stream.FeedParts([]domain.ResponsePart{makeCallPart("router_emit", raw, "id")})
		}
		if first := feed(`{"content":"partial"`); len(first) != 1 || first[0].Part["text"] != "partial" {
			t.Fatalf("missing partial delta: %v", first)
		}
		if got := feed(tail); len(got) != 0 {
			t.Errorf("tail %q emitted %v", tail, got)
		}
		if _, _, finish := stream.RewriteFinish(wire.FinishStop, true); finish != "MALFORMED_FUNCTION_CALL" {
			t.Errorf("tail %q: got %q", tail, finish)
		}
	}
}

func makeCallPart(name string, args string, callID string) domain.ResponsePart {
	return domain.ResponsePart{FunctionCall: map[string]any{
		"name": name, "args": args, "call_id": callID,
	}}
}

func TestStreamRestoreSyntheticChannel(t *testing.T) {
	ctx := &AntiTruncationContext{ToolName: "router_emit", Active: true}
	s := NewAntiTruncationStream(ctx)

	// The synthetic call's JSON argument arrives in fragments; each
	// fragment yields its incremental delta as a text part.
	out := s.FeedParts([]domain.ResponsePart{makeCallPart("router_emit", "{\"content\": \"Hel", "c1")})
	if len(out) != 1 {
		t.Fatalf("expected first delta, got %v", out)
	}
	if text, _ := out[0].Part["text"].(string); text != "Hel" {
		t.Fatalf("unexpected first delta: %q", text)
	}
	out = s.FeedParts([]domain.ResponsePart{makeCallPart("router_emit", "lo world\"}", "c1")})
	out = append(out, s.FeedParts([]domain.ResponsePart{makeCallPart("router_emit", "}", "c1")})...)
	if len(out) != 1 {
		t.Fatalf("expected one completion delta, got %v", out)
	}
	text, _ := out[0].Part["text"].(string)
	if text != "lo world" {
		t.Fatalf("unexpected restored text: %q", text)
	}
	if !ctx.SyntheticSeen {
		t.Fatalf("expected synthetic channel seen: %+v", ctx)
	}
	if s.channel != "synthetic" {
		t.Fatalf("expected synthetic channel, got %q", s.channel)
	}
	s.Done()
	if !ctx.Restored || !ctx.StreamDone {
		t.Fatalf("expected restored stream: %+v", ctx)
	}

	// Plain text arriving after the synthetic channel won must be suppressed.
	plain := domain.ResponsePart{Text: "echo", TextPresent: true}
	out = s.FeedParts([]domain.ResponsePart{plain})
	if len(out) != 1 {
		t.Fatalf("expected the part to pass (stripped), got %d", len(out))
	}
	if text, _ := out[0].Part["text"].(string); text != "" {
		t.Fatalf("plain text must be suppressed after synthetic won, got %q", text)
	}
}

func TestStreamRestorePlainWins(t *testing.T) {
	ctx := &AntiTruncationContext{ToolName: "router_emit", Active: true}
	s := NewAntiTruncationStream(ctx)

	plain := domain.ResponsePart{Text: "direct answer", TextPresent: true}
	out := s.FeedParts([]domain.ResponsePart{plain})
	if len(out) != 1 {
		t.Fatalf("expected passthrough, got %v", out)
	}
	if text, _ := out[0].Part["text"].(string); text != "direct answer" {
		t.Fatalf("unexpected text: %q", text)
	}

	// A synthetic call arriving after plain won is decoded but suppressed.
	out = s.FeedParts([]domain.ResponsePart{makeCallPart("router_emit", "{\"content\": \"dup\"}", "c1")})
	for _, part := range out {
		if text, _ := part.Part["text"].(string); text == "dup" {
			t.Fatal("synthetic text must be suppressed when plain won")
		}
	}
	if !ctx.PlainSeen {
		t.Fatal("expected plain channel")
	}
}

func TestStreamHeldPrefixFlush(t *testing.T) {
	ctx := &AntiTruncationContext{ToolName: "router_emit", Active: true}
	s := NewAntiTruncationStream(ctx)

	// A name-only fragment that looks like a display-name prefix is held.
	out := s.FeedParts([]domain.ResponsePart{{FunctionCall: map[string]any{"name": "router_em", "call_id": "c1"}}})
	if len(out) != 0 {
		t.Fatalf("prefix fragment must be held, got %v", out)
	}
	// Stream ends without evidence: flush as a real call.
	out = s.Done()
	if len(out) != 1 {
		t.Fatalf("expected flushed held call, got %v", out)
	}
	call, _ := out[0].Part["functionCall"].(map[string]any)
	if call == nil || call["name"] != "router_em" {
		t.Fatalf("unexpected flushed call: %v", out[0].Part)
	}
}

func TestStreamFinishRewrite(t *testing.T) {
	ctx := &AntiTruncationContext{ToolName: "router_emit", Active: true}
	s := NewAntiTruncationStream(ctx)
	// An incomplete synthetic call (content string never closed).
	s.FeedParts([]domain.ResponsePart{makeCallPart("router_emit", "{\"content\": \"partial", "c1")})
	reason, set, text := s.RewriteFinish(wire.FinishStop, true)
	if reason != incompleteFinishWire || text != "MALFORMED_FUNCTION_CALL" || !set {
		t.Fatalf("expected MALFORMED_FUNCTION_CALL rewrite, got reason=%d text=%q", reason, text)
	}

	// A complete synthetic call keeps the STOP reason.
	ctx2 := &AntiTruncationContext{ToolName: "router_emit", Active: true}
	s2 := NewAntiTruncationStream(ctx2)
	s2.FeedParts([]domain.ResponsePart{makeCallPart("router_emit", "{\"content\": \"ok\"}", "c1")})
	reason2, _, text2 := s2.RewriteFinish(wire.FinishStop, true)
	if reason2 != wire.FinishStop || text2 != "STOP" {
		t.Fatalf("expected STOP to survive, got %d %q", reason2, text2)
	}
}

func TestRestoreUnaryOutput(t *testing.T) {
	ctx := &AntiTruncationContext{ToolName: "router_emit", Active: true}
	output := &domain.ModelOutput{Candidates: []domain.Candidate{{
		FinishReason: wire.FinishStop,
		FunctionCalls: []map[string]any{
			{"name": "router_emit", "args": map[string]any{"content": "restored body"}, "call_id": "c1"},
		},
		OrderedParts: []domain.ResponsePart{
			{FunctionCall: map[string]any{"name": "router_emit", "args": map[string]any{"content": "restored body"}, "call_id": "c1"}},
		},
	}}}
	RestoreAntiTruncationOutput(output, ctx)
	if !ctx.Restored {
		t.Fatal("expected restored")
	}
	if output.Candidates[0].Text != "restored body" {
		t.Fatalf("unexpected text: %q", output.Candidates[0].Text)
	}
	if len(output.Candidates[0].FunctionCalls) != 0 {
		t.Fatalf("expected synthetic call removed, got %v", output.Candidates[0].FunctionCalls)
	}
}

func TestResolveModelVariantGating(t *testing.T) {
	// Without panel selection the variant must not activate.
	res, ok := ResolveModelVariant("gemini-3.7-flash-at")
	if ok || res.AntiTruncation {
		t.Fatalf("variant must require panel selection: %+v ok=%v", res, ok)
	}
	if res.ModelPath != "gemini-3.7-flash-at" {
		t.Fatalf("model path must be untouched, got %q", res.ModelPath)
	}
}

func TestPrepareCoexistsWithClientTools(t *testing.T) {
	// A function declarations container must coexist with the synthetic decl.
	req := &wire.Request{
		Model: "gemini-3.7-flash",
		Contents: []*wire.Content{
			{Role: "user", Parts: []*wire.Part{{Text: strPtr("hello")}}},
		},
		Tools: []any{[]any{nil, []any{[]any{"client_tool", "does things"}}}},
	}
	gemini := &GeminiRequest{}
	ctx := PrepareAntiTruncation(gemini, req, boolPtr(true))
	if !ctx.Active {
		t.Fatalf("expected active transport, skip=%s", ctx.Skip)
	}
	if len(req.Tools) != 1 {
		t.Fatalf("expected tools container preserved, got %d", len(req.Tools))
	}
	container, _ := req.Tools[0].([]any)
	decls, _ := container[1].([]any)
	if len(decls) != 2 {
		t.Fatalf("expected synthetic decl appended, got %d", len(decls))
	}
	if len(req.Contents) != 2 {
		t.Fatalf("expected instruction content appended, got %d", len(req.Contents))
	}
}

func TestPrepareSkipsToolHistory(t *testing.T) {
	req := &wire.Request{
		Model: "gemini-3.7-flash",
		Contents: []*wire.Content{
			{Role: "user", Parts: []*wire.Part{{Text: strPtr("hello")}}},
			{Role: "model", Parts: []*wire.Part{{FunctionCall: []any{"t", map[string]any{}}}}},
		},
	}
	ctx := PrepareAntiTruncation(&GeminiRequest{}, req, boolPtr(true))
	if ctx.Skip != "tool-history" || ctx.Active {
		t.Fatalf("expected tool-history skip, got %q active=%v", ctx.Skip, ctx.Active)
	}
}

func strPtr(s string) *string { return &s }

func boolPtr(b bool) *bool { return &b }
