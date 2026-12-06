package application

import (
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
			OpenAIResponse(response, "model")
		}
	})
	b.Run("claude", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ClaudeResponse(response, "model")
		}
	})
}
