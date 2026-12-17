package application

import (
	"context"
	"strings"
	"testing"
)

func BenchmarkUnaryCompatMultipart(b *testing.B) {
	text := strings.Repeat("x", 256)
	parts := make([]any, 0, 2048)
	for _, thought := range []bool{true, false} {
		for range 1024 {
			parts = append(parts, map[string]any{"text": text, "thought": thought})
		}
	}
	response := map[string]any{"candidates": []any{map[string]any{
		"content": map[string]any{"parts": parts},
	}}}
	b.Run("openai", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			OpenAIResponseWithContext(context.Background(), response, "model")
		}
	})
	b.Run("claude", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ClaudeResponseWithContext(context.Background(), response, "model")
		}
	})
}

// Measure only response assembly, without JSON encoding or network I/O.
func BenchmarkInlineImageOutput(b *testing.B) {
	data := strings.Repeat("QUJD", 1<<18)
	image := map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": data}}
	text := map[string]any{"text": "caption"}
	for _, tc := range []struct {
		name  string
		parts []any
	}{
		{"text", []any{text}},
		{"image", []any{image}},
		{"caption", []any{text, image}},
		{"four", []any{text, image, image, image, image}},
	} {
		frame := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": tc.parts}}}}
		b.Run(tc.name+"/ResponsesJSON", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ResponsesResponseWithContext(context.Background(), frame, "model")
			}
		})
		b.Run(tc.name+"/ChatJSON", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				OpenAIResponseWithContext(context.Background(), frame, "model")
			}
		})
		b.Run(tc.name+"/ResponsesSSE", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				frames := make(chan map[string]any, 1)
				frames <- frame
				close(frames)
				for range ResponsesStreamWithContext(context.Background(), frames, "model") {
				}
			}
		})
	}
}
