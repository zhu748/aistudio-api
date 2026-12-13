package application

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/signatures"
)

func TestChatReasoningDetailBoundaries(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("fixture-detail-signature"))
	other := base64.StdEncoding.EncodeToString([]byte("fixture-scalar-signature"))
	details := []any{
		map[string]any{"type": "reasoning.summary", "summary": "甲\n", "text": "unused"},
		map[string]any{"type": "unknown", "text": "skipped"},
		map[string]any{"type": "reasoning.text", "summary": "missing text"},
		map[string]any{"text": "", "signature": sig, "format": "google-gemini-v1"},
		map[string]any{"text": "e\u0301", "summary": "unused"},
		map[string]any{"summary": "尾 "},
	}
	const full = "甲\ne\u0301尾 "
	for _, tt := range []struct {
		name        string
		scalar      any
		sig         string
		wantDetails bool
	}{
		{"details alone", nil, "", true},
		{"exact", full, "", true},
		{"short", "甲\ne\u0301尾", "", false},
		{"long", full + "!", "", false},
		{"different middle", "甲\né尾 ", "", false},
		{"different first", "乙\ne\u0301尾 ", "", false},
		{"signed scalar", full, other, false},
		{"signed empty scalar", "", other, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg := map[string]any{"role": "assistant", "content": "answer", "reasoning_details": details, "reasoning_content": tt.scalar, "thoughtSignature": tt.sig}
			req, _, err := (&Service{}).OpenAIRequestFromObject(t.Context(), map[string]any{"model": "fixture", "messages": []any{msg}})
			if err != nil {
				t.Fatal(err)
			}
			want := []map[string]any{{"text": tt.scalar, "thought": true}}
			if tt.wantDetails {
				want = []map[string]any{
					{"text": "甲\n", "thought": true},
					{"text": "", "thought": true, "thoughtSignature": sig},
					{"text": "e\u0301", "thought": true},
					{"text": "尾 ", "thought": true},
				}
			} else if tt.sig != "" {
				want[0]["thoughtSignature"] = tt.sig
			}
			want = append(want, map[string]any{"text": "answer"})
			if len(req.Contents) != 1 || !reflect.DeepEqual(req.Contents[0].Parts, want) || req.MigrateHistory != (tt.wantDetails || tt.sig != "") {
				t.Fatalf("got %#v (migrate=%t), want %#v", req.Contents, req.MigrateHistory, want)
			}
		})
	}
}

func TestChatReasoningScalarKeepsLaterToolDetails(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("fixture-tool-signature"))
	for _, scalar := range []string{"onetwo", "different"} {
		trace := signatures.NewTrace("openai")
		msg := map[string]any{
			"role": "assistant", "reasoning_content": scalar,
			"reasoning_details": []any{
				map[string]any{"text": "one"},
				map[string]any{"text": "two", "signature": sig, "format": "foreign"},
				map[string]any{"type": "reasoning.encrypted", "data": sig, "id": "call"},
			},
			"tool_calls": []any{map[string]any{"id": "call", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"}}},
		}
		req, _, err := (&Service{}).OpenAIRequestFromObject(requestctx.WithTrace(t.Context(), trace), map[string]any{"model": "fixture", "messages": []any{msg}})
		if err != nil {
			t.Fatal(err)
		}
		parts := req.Contents[0].Parts
		if len(parts) != 2 || parts[0]["text"] != scalar || parts[0]["thoughtSignature"] != nil || parts[1]["thoughtSignature"] != sig || trace.ClientDropped != 1 {
			t.Fatalf("scalar=%q: got %#v, drops=%d", scalar, parts, trace.ClientDropped)
		}
	}
}

// Convert an already decoded Chat history. Exclude parsing and wire encoding.
func BenchmarkChatReasoningHistory(b *testing.B) {
	svc := &Service{}
	sig := base64.StdEncoding.EncodeToString([]byte("fixture-detail-signature"))
	for _, size := range []struct {
		name         string
		count, bytes int
	}{
		{"short", 2, 32}, {"large", 64, 16 << 10},
	} {
		piece := strings.Repeat("x", size.bytes)
		details := make([]any, size.count)
		for i := range details {
			details[i] = map[string]any{"type": "reasoning.text", "text": piece}
		}
		details[0] = map[string]any{"text": piece, "signature": sig, "format": "google-gemini-v1"}
		for _, mode := range []string{"details", "mirror", "mismatch"} {
			msg := map[string]any{"role": "assistant", "reasoning_details": details}
			want := size.count
			if mode != "details" {
				scalar := strings.Repeat(piece, size.count)
				if mode == "mismatch" {
					scalar = "y" + scalar[1:]
					want = 1
				}
				msg["reasoning_content"] = scalar
			}
			raw := map[string]any{"model": "fixture", "messages": []any{msg}}
			b.Run(size.name+"/"+mode, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					req, _, err := svc.OpenAIRequestFromObject(b.Context(), raw)
					if err != nil || len(req.Contents) != 1 || len(req.Contents[0].Parts) != want {
						b.Fatalf("unexpected history: %v", err)
					}
				}
			})
		}
	}
}
