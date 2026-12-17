package application

import (
	"context"
	"encoding/base64"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

func TestStopSequenceBufferCrossChunkAndUnaryAdapters(t *testing.T) {
	// 1. Cross-chunk split stop sequence "STOP!" across 3 chunks.
	buf := NewStopSequenceBuffer([]string{"STOP!", "END"})
	var emitted strings.Builder
	emitted.WriteString(buf.Feed("Hello ST", false))
	emitted.WriteString(buf.Feed("OP! trailing", false))
	emitted.WriteString(buf.Feed(" ignored", true))
	if !buf.Matched() || buf.Hit() != "STOP!" {
		t.Fatalf("expected Hit=STOP!, got matched=%v hit=%q", buf.Matched(), buf.Hit())
	}
	if emitted.String() != "Hello " {
		t.Fatalf("emitted = %q, want %q", emitted.String(), "Hello ")
	}

	// 2. OpenAI unary stop sequence truncation.
	geminiResp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": "Alpha Beta STOP! Gamma"}},
				},
				"finishReason": "STOP",
			},
		},
	}
	oai := OpenAIResponseWithContext(t.Context(), geminiResp, "gpt-4o", "STOP!")
	choices := oai["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "Alpha Beta " {
		t.Fatalf("OpenAI unary stop truncation got %q, want %q", msg["content"], "Alpha Beta ")
	}

	// 3. Claude unary stop sequence truncation + stop_sequence field.
	cl := ClaudeResponseWithContext(t.Context(), geminiResp, "claude-3-5-sonnet", "STOP!")
	if cl["stop_reason"] != "stop_sequence" || cl["stop_sequence"] != "STOP!" {
		t.Fatalf("Claude unary stop metadata got reason=%v seq=%v", cl["stop_reason"], cl["stop_sequence"])
	}
	blocks := toMapSlice(t, cl["content"])
	if len(blocks) != 1 || blocks[0]["text"] != "Alpha Beta " {
		t.Fatalf("Claude unary content got %#v", blocks)
	}

	// 4. OpenAI streaming split-chunk stop sequence.
	frames := make(chan map[string]any, 4)
	frames <- map[string]any{
		"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "Hi ST"}}}}},
	}
	frames <- map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"parts": []any{map[string]any{"text": "OP! secret"}}},
			"finishReason": "STOP",
		}},
	}
	close(frames)
	var oaiText strings.Builder
	for ev := range OpenAIStreamWithContext(t.Context(), frames, "gpt-4o", false, "STOP!") {
		if ev.Data == nil {
			continue
		}
		if cs, ok := ev.Data["choices"].([]any); ok && len(cs) > 0 {
			if delta, ok := cs[0].(map[string]any)["delta"].(map[string]any); ok {
				if s, ok := delta["content"].(string); ok {
					oaiText.WriteString(s)
				}
			}
		} else if cs, ok := ev.Data["choices"].([]map[string]any); ok && len(cs) > 0 {
			if delta, ok := cs[0]["delta"].(map[string]any); ok {
				if s, ok := delta["content"].(string); ok {
					oaiText.WriteString(s)
				}
			}
		}
	}
	if oaiText.String() != "Hi " {
		t.Fatalf("OpenAI stream stop sequence emitted %q, want %q", oaiText.String(), "Hi ")
	}

	// 5. Claude streaming split-chunk stop sequence.
	cFrames := make(chan map[string]any, 4)
	cFrames <- map[string]any{
		"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "Hi EN"}}}}},
	}
	cFrames <- map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"parts": []any{map[string]any{"text": "D tail"}}},
			"finishReason": "STOP",
		}},
	}
	close(cFrames)
	var clText strings.Builder
	var finalStopReason, finalStopSeq string
	for ev := range ClaudeStreamWithContext(t.Context(), cFrames, "claude-3-5-sonnet", "END") {
		switch ev.Event {
		case "content_block_delta":
			if d, ok := ev.Data["delta"].(map[string]any); ok && d["type"] == "text_delta" {
				clText.WriteString(d["text"].(string))
			}
		case "message_delta":
			if d, ok := ev.Data["delta"].(map[string]any); ok {
				finalStopReason, _ = d["stop_reason"].(string)
				finalStopSeq, _ = d["stop_sequence"].(string)
			}
		}
	}
	if clText.String() != "Hi " || finalStopReason != "stop_sequence" || finalStopSeq != "END" {
		t.Fatalf("Claude stream stop got text=%q reason=%q seq=%q", clText.String(), finalStopReason, finalStopSeq)
	}
}

func toMapSlice(t *testing.T, v any) []map[string]any {
	t.Helper()
	switch s := v.(type) {
	case []map[string]any:
		return s
	case []any:
		out := make([]map[string]any, 0, len(s))
		for _, item := range s {
			m, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("expected map[string]any element, got %T", item)
			}
			out = append(out, m)
		}
		return out
	default:
		t.Fatalf("expected slice of maps, got %T", v)
		return nil
	}
}

func TestClaudeKeepsSignedThinkingSeparateAndCoalescesUnsignedBlocks(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("thought-sig-1"))
	geminiResp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true, "text": "step 1"},
						map[string]any{"thought": true, "text": ". "},
						map[string]any{"thought": true, "text": "step 2.", "thoughtSignature": sig},
						map[string]any{"thoughtSignature": sig},
						map[string]any{"thought": true, "text": "step 3."},
						map[string]any{"text": "Hello "},
						map[string]any{"text": "world!"},
					},
				},
				"finishReason": "STOP",
			},
		},
	}
	cl := ClaudeResponseWithContext(t.Context(), geminiResp, "claude-3-7-sonnet")
	blocks := toMapSlice(t, cl["content"])
	if len(blocks) != 4 {
		t.Fatalf("expected three thinking blocks and one text block, got %#v", blocks)
	}
	if blocks[0]["type"] != "thinking" || blocks[0]["thinking"] != "step 1. " || blocks[0]["signature"] != "" {
		t.Fatalf("unexpected thinking block: %#v", blocks[0])
	}
	if blocks[1]["thinking"] != "step 2." || decodeSignatureEnvelope(pickString(blocks[1], "signature")) != sig ||
		blocks[2]["thinking"] != "step 3." || blocks[2]["signature"] != "" {
		t.Fatalf("thinking signature crossed a part boundary: %#v", blocks)
	}
	if blocks[3]["type"] != "text" || blocks[3]["text"] != "Hello world!" {
		t.Fatalf("unexpected text block: %#v", blocks[3])
	}
	frames := make(chan map[string]any, 1)
	frames <- geminiResp
	close(frames)
	var streamed []string
	for event := range ClaudeStreamWithContext(t.Context(), frames, "claude-3-7-sonnet") {
		switch event.Event {
		case "content_block_start":
			streamed = append(streamed, "")
		case "content_block_delta":
			idx, _ := asInt(event.Data["index"])
			delta := pickMap(event.Data, "delta")
			streamed[idx] += pickString(delta, "thinking", "text")
			if signature := pickString(delta, "signature"); signature != "" {
				streamed[idx] += "|" + decodeSignatureEnvelope(signature)
			}
		}
	}
	if len(streamed) != 4 || streamed[0] != "step 1. " || streamed[1] != "step 2.|"+sig || streamed[2] != "step 3." || streamed[3] != "Hello world!" {
		t.Fatalf("unexpected streamed blocks: %q", streamed)
	}
}

func TestResponsesOutputOrderingAndStreamLifecycle(t *testing.T) {
	geminiResp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true, "text": "Reasoning trace"},
						map[string]any{"text": "Before call"},
						map[string]any{"functionCall": map[string]any{"id": "fc_1", "name": "lookup", "args": map[string]any{"q": "go"}}},
						map[string]any{"text": "After call"},
					},
				},
				"finishReason": "STOP",
			},
		},
	}
	resp := ResponsesResponseWithContext(t.Context(), geminiResp, "gpt-5")
	output := toMapSlice(t, resp["output"])
	if len(output) != 4 {
		t.Fatalf("expected 4 interleaved output items [reasoning, message, function_call, message], got %#v", output)
	}
	if output[0]["type"] != "reasoning" || output[1]["type"] != "message" || output[2]["type"] != "function_call" || output[3]["type"] != "message" {
		t.Fatalf("unexpected interleaved output order: %v, %v, %v, %v", output[0]["type"], output[1]["type"], output[2]["type"], output[3]["type"])
	}
	if c1 := pickList(output[1], "content"); pickString(asMap(c1[0]), "text") != "Before call" {
		t.Fatalf("first message content = %#v, want Before call", c1)
	}
	if c3 := pickList(output[3], "content"); pickString(asMap(c3[0]), "text") != "After call" {
		t.Fatalf("second message content = %#v, want After call", c3)
	}

	// Verify ResponsesStreamWithContext emits reasoning_summary_part.added lazily (only when reasoning arrives)
	// and emits full function_call lifecycle events.
	frames := make(chan map[string]any, 3)
	frames <- map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"parts": []any{
				map[string]any{"functionCall": map[string]any{"id": "call_1", "name": "ping", "args": map[string]any{"n": 1}}},
			}},
			"finishReason": "STOP",
		}},
	}
	close(frames)

	var events []string
	for ev := range ResponsesStreamWithContext(t.Context(), frames, "gpt-5") {
		events = append(events, ev.Event)
	}
	joined := strings.Join(events, ",")
	if strings.Contains(joined, "reasoning_summary_part.added") {
		t.Fatalf("reasoning_summary_part.added must not be emitted when no reasoning text arrived: %v", events)
	}
	for _, want := range []string{
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected Responses SSE event %q in %v", want, events)
		}
	}
}

func TestAntiTruncationArgumentTextEdgeCasesAndCrossChunkSignature(t *testing.T) {
	atCtx := &AntiTruncationContext{
		Active:    true,
		ToolName:  "router_emit",
		DeclNames: map[string]bool{},
	}

	// 1. Unary RestoreAntiTruncationOutput with top-level argument_text holding
	// valid content JSON, empty object "{}", and non-object JSON "[1,2,3]".
	out := &domain.ModelOutput{
		Candidates: []domain.Candidate{{
			OrderedParts: []domain.ResponsePart{
				{
					FunctionCall: map[string]any{
						"id":            "syn_1",
						"name":          "router_emit",
						"argument_text": `{"content":"restored text"}`,
					},
				},
				{
					FunctionCall: map[string]any{
						"id":            "syn_2",
						"name":          "router_emit",
						"argument_text": "{}",
					},
				},
				{
					FunctionCall: map[string]any{
						"id":            "syn_3",
						"name":          "router_emit",
						"argument_text": "[1,2,3]",
					},
				},
			},
			FinishReason:    1,
			FinishReasonSet: true,
		}},
	}
	RestoreAntiTruncationOutput(out, atCtx)
	parts := out.Candidates[0].OrderedParts
	if len(parts) == 0 || parts[0].Text != "restored text" {
		t.Fatalf("expected first part restored as text %q, got %#v", "restored text", parts)
	}
	for _, p := range parts {
		if p.FunctionCall != nil && p.FunctionCall["name"] == "router_emit" {
			t.Fatalf("synthetic router_emit call leaked after RestoreAntiTruncationOutput: %#v", parts)
		}
	}

	// 2. Streaming AntiTruncationStream preserves ThoughtSignature across partial router_emit chunks
	// even when the first chunk has no emittable content delta yet.
	sig := base64.StdEncoding.EncodeToString([]byte("stream-sig-bytes"))
	stream := NewAntiTruncationStream(atCtx)
	_ = stream.FeedParts([]domain.ResponsePart{
		{
			ThoughtSignature: sig,
			FunctionCall: map[string]any{
				"id":            "syn_stream",
				"name":          "router_emit",
				"argument_text": `{"content":`,
			},
		},
	})
	emitted := stream.FeedParts([]domain.ResponsePart{
		{
			FunctionCall: map[string]any{
				"id":            "syn_stream",
				"name":          "router_emit",
				"argument_text": `"Hello world"}`,
			},
		},
	})
	emitted = append(emitted, stream.Done()...)
	var foundText strings.Builder
	var foundSig string
	for _, op := range emitted {
		if txt, ok := op.Part["text"].(string); ok {
			foundText.WriteString(txt)
		}
		if s, ok := op.Part["thoughtSignature"].(string); ok && s != "" {
			foundSig = s
		} else if op.ThoughtSignature != "" {
			foundSig = op.ThoughtSignature
		}
	}
	if foundText.String() != "Hello world" || foundSig != sig {
		t.Fatalf("stream anti-truncation got text=%q sig=%q, want text=%q sig=%q (emitted=%#v)",
			foundText.String(), foundSig, "Hello world", sig, emitted)
	}
}

func TestMediaSSRFBlocksPrivateAndSpecialHosts(t *testing.T) {
	disallowedIPs := []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"100.64.0.1",
		"169.254.169.254",
		"198.18.0.1",
		"255.255.255.255",
		"::1",
		"64:ff9b::1.2.3.4",
		"2001:db8::1",
		"fe80::1",
		"fc00::1",
	}
	for _, raw := range disallowedIPs {
		ip := net.ParseIP(raw)
		if !isDisallowedIP(ip) {
			t.Errorf("isDisallowedIP(%s) = false, want true", raw)
		}
	}
	if isDisallowedIP(net.ParseIP("8.8.8.8")) {
		t.Errorf("isDisallowedIP(8.8.8.8) = true, want false")
	}

	ctx := context.Background()
	for _, u := range []string{
		"http://localhost./img.png",
		"http://service.local/img.png",
		"http://metadata.internal/img.png",
		"http://169.254.169.254/latest/meta-data/",
		"http://user:pass@example.com/img.png",
	} {
		if err := validatePublicURL(ctx, u, false); err == nil {
			t.Errorf("validatePublicURL(%q, requireDNS=false) succeeded, want SSRF error", u)
		}
	}
}

func TestResolveCompatModelProviderPrefixesAndHyphenPrefix(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	yamlContent := `anti_truncation:
  enabled: false
  tool_name: router_emit
  model_variants:
    enabled: true
    models:
      - gemini-3.8-flash
compat:
  openai:
    default_model: gemini-3.7-flash
    model_mapping:
      "gpt-4*": gemini-4-argon
  claude:
    default_model: gemini-3.7-flash
    model_mapping:
      "claude-opus-*": gemini-4-carbon
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	svc := &Service{Settings: &config.Settings{}}

	// Provider prefix stripping: "openai/gpt-4o" -> matches "gpt-4*" -> gemini-4-argon.
	if got := svc.ResolveCompatModel("openai", "openai/gpt-4o"); got != "gemini-4-argon" {
		t.Fatalf("ResolveCompatModel(openai, openai/gpt-4o) = %q, want gemini-4-argon", got)
	}
	// Hyphen-prefix matching: "anthropic/claude-opus-4-6" -> gemini-4-carbon.
	if got := svc.ResolveCompatModel("claude", "anthropic/claude-opus-4-6"); got != "gemini-4-carbon" {
		t.Fatalf("ResolveCompatModel(claude, anthropic/claude-opus-4-6) = %q, want gemini-4-carbon", got)
	}
	// Direct Gemini model with provider prefix + [防截断] suffix resolves via ResolveModelVariant.
	resolved := svc.ResolveCompatModel("openai", "google/gemini-3.8-flash[防截断]")
	if resolved != "gemini-3.8-flash[防截断]" {
		t.Fatalf("ResolveCompatModel(google/gemini-3.8-flash[防截断]) = %q, want gemini-3.8-flash[防截断]", resolved)
	}
	if variant, ok := ResolveModelVariant(resolved); !ok || !variant.AntiTruncation || !variant.Buffered || variant.ModelPath != "gemini-3.8-flash" {
		t.Fatalf("ResolveModelVariant(%q) = (%+v, %v), want active buffered variant for gemini-3.8-flash", resolved, variant, ok)
	}
	// AntiTruncation PrepareAntiTruncation skips when audio/video modalities requested.
	req := &wire.Request{
		Model:            "gemini-3.8-flash",
		GenerationConfig: &wire.GenerationConfig{},
	}
	req.GenerationConfig.Set(wire.GCResponseModalities, []any{"AUDIO"})
	on := true
	atCtx := PrepareAntiTruncation(&GeminiRequest{}, req, &on)
	if atCtx.Active {
		t.Fatalf("PrepareAntiTruncation must stay inactive when GCResponseModalities requests AUDIO")
	}
}
