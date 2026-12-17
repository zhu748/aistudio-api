package application

import (
	"context"
	"encoding/base64"
	"testing"

	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/signatures"
)

func TestChatCompletionPreservesOnlyAnOwnedThoughtSignature(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("fixture-owned-thought"))
	withSig := map[string]any{"thought": true, "text": "think", "thoughtSignature": sig}
	unsigned := map[string]any{"thought": true, "text": "again"}
	detached := map[string]any{"thoughtSignature": sig}
	answer := map[string]any{"text": "answer"}
	for _, tt := range []struct {
		name          string
		parts         []any
		wantReasoning string
		wantSignature string
		wantDrops     int
	}{
		{"owned", []any{withSig, answer, detached}, "think", sig, 1},
		{"detached", []any{unsigned, answer, detached}, "again", "", 1},
		{"boundaries", []any{withSig, unsigned, answer}, "thinkagain", "", 1},
		{"after answer", []any{answer, withSig}, "think", "", 1},
		{"signed empty", []any{map[string]any{"thought": true, "text": "", "thoughtSignature": sig}, answer}, "", sig, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frame := func(parts []any) map[string]any {
				return map[string]any{"candidates": []any{map[string]any{
					"finishReason": "STOP", "content": map[string]any{"parts": parts},
				}}}
			}
			for _, stream := range []bool{false, true} {
				trace := signatures.NewTrace("openai")
				ctx := requestctx.WithTrace(context.Background(), trace)
				var carrier map[string]any
				var reasoning string
				if stream {
					frames := make(chan map[string]any, len(tt.parts))
					for _, part := range tt.parts {
						frames <- frame([]any{part})
					}
					close(frames)
					for event := range OpenAIStreamWithContext(ctx, frames, "fixture", false) {
						choice := asMap(pickList(event.Data, "choices")[0])
						delta := pickMap(choice, "delta")
						reasoning += pickString(delta, "reasoning_content")
						if choice["finish_reason"] != nil {
							carrier = delta
						}
					}
				} else {
					result := OpenAIResponseWithContext(ctx, frame(tt.parts), "fixture")
					carrier = pickMap(asMap(pickList(result, "choices")[0]), "message")
					reasoning = pickString(carrier, "reasoning_content")
				}
				if reasoning != tt.wantReasoning || claudeBlockSignature(carrier) != tt.wantSignature {
					t.Fatalf("stream=%t thought=%q carrier=%#v", stream, reasoning, carrier)
				}
				if tt.wantSignature != "" && tt.wantReasoning == "" && carrier["reasoning_content"] != "" {
					t.Fatalf("signed empty thought lost its explicit text: %#v", carrier)
				}
				var sent int
				if tt.wantSignature != "" {
					sent = 1
				}
				out := pickMap(trace.ToDict(), "client_out")
				if out["total_sigs"] != sent || out["dropped"] != tt.wantDrops {
					t.Fatalf("stream=%t incorrect output trace: %#v", stream, out)
				}
			}
		})
	}
}

func TestChatAssistantHistoryRetainsSignatureWithoutRepeatingReasoning(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("fixture-owned-thought"))
	for _, tt := range []struct {
		name, text, sig string
		message         map[string]any
	}{
		{"echoed", "think", sig, map[string]any{"reasoning_content": "think", "extra_content": chatSignatureExtra(sig)}},
		{"legacy", "think", sig, map[string]any{"reasoning": "think", "thoughtSignature": sig}},
		{"empty", "", sig, map[string]any{"reasoning_content": "", "extra_content": chatSignatureExtra(sig)}},
		{"mirror", "think", sig, map[string]any{
			"reasoning_content": "think", "reasoning_details": []any{map[string]any{"text": "think", "signature": sig, "format": "google-gemini-v1"}},
		}},
		{"foreign", "think", "", map[string]any{
			"reasoning_content": "think", "reasoning_details": []any{map[string]any{"text": "think", "signature": sig, "format": "openai-responses-v1"}},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.message["role"] = "assistant"
			tt.message["content"] = "answer"
			req, _, err := (&Service{}).OpenAIRequestFromObject(context.Background(), map[string]any{
				"model": "gemini-3.8-flash", "messages": []any{tt.message},
			})
			if err != nil {
				t.Fatal(err)
			}
			parts := req.Contents[0].Parts
			if len(parts) != 2 || parts[0]["text"] != tt.text || parts[0]["thought"] != true || pickString(parts[0], "thoughtSignature") != tt.sig || parts[1]["text"] != "answer" {
				t.Fatalf("invalid replay parts: %#v", parts)
			}
		})
	}
}

func TestResponsesKeepsSignaturesOnTheirOwnReasoningItems(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("fixture-owned-thought"))
	frame := map[string]any{"candidates": []any{map[string]any{
		"finishReason": "STOP", "content": map[string]any{"parts": []any{
			map[string]any{"thought": true, "text": "before"},
			map[string]any{"thought": true, "text": "owned", "thoughtSignature": sig},
			map[string]any{"thought": true, "text": "after"},
			map[string]any{"thoughtSignature": sig},
			map[string]any{"text": "answer"},
		}},
	}}}
	check := func(items []map[string]any) {
		t.Helper()
		if len(items) != 4 {
			t.Fatalf("expected three reasoning items and a message, got %#v", items)
		}
		for i, text := range []string{"before", "owned", "after"} {
			item := items[i]
			summary := pickList(item, "summary")
			wantSig := ""
			if i == 1 {
				wantSig = sig
			}
			if pickString(item, "type") != "reasoning" || len(summary) != 1 || pickString(asMap(summary[0]), "text") != text ||
				decodeSignatureEnvelope(pickString(item, "encrypted_content")) != wantSig {
				t.Fatalf("signature crossed a reasoning item boundary: %#v", item)
			}
		}
	}
	check(toMapSlice(t, ResponsesResponseWithContext(t.Context(), frame, "fixture")["output"]))
	frames := make(chan map[string]any, 1)
	frames <- frame
	close(frames)
	var streamed []map[string]any
	for event := range ResponsesStreamWithContext(t.Context(), frames, "fixture") {
		if event.Event == "response.output_item.done" {
			streamed = append(streamed, pickMap(event.Data, "item"))
		}
	}
	check(streamed)
}
