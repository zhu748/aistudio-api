package application

import "testing"

func BenchmarkValidateCompatibilityHistory(b *testing.B) {
	for _, tt := range []struct {
		name string
		kind GenerationShape
	}{
		{"chat", ChatCompletionShape},
		{"messages", ClaudeMessageShape},
	} {
		b.Run(tt.name, func(b *testing.B) {
			turns := make([]any, 500)
			for i := range turns {
				role := "user"
				if i%2 != 0 {
					role = "assistant"
				}
				turns[i] = map[string]any{
					"role": role, "content": []any{map[string]any{"type": "text", "text": "fixture"}},
				}
			}
			body := map[string]any{"model": "fixture", "messages": turns, "stream": true}
			b.ReportAllocs()
			for b.Loop() {
				if err := NormalizeGenerationShape(body, tt.kind); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
