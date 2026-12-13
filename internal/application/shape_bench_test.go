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

// Convert already parsed history; exclude JSON decoding and provider latency.
func BenchmarkHistoryTurns(b *testing.B) {
	for _, tc := range []struct {
		name           string
		turns, perRole int
	}{
		{"single", 1, 1},
		{"alternating512", 512, 1},
		{"pairs512", 512, 2},
		{"same64", 64, 64},
		{"same512", 512, 512},
		{"same2048", 2048, 2048},
	} {
		req := &GeminiRequest{Model: "gemini-3.1-pro-preview"}
		for i := range tc.turns {
			role := "user"
			if (i/tc.perRole)%2 == 1 {
				role = "model"
			}
			req.Contents = append(req.Contents, GeminiContent{Role: role, Parts: []map[string]any{{"text": "fixture"}}})
		}
		b.Run("generate/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				got, _, _, err := BuildWireRequest(req)
				if err != nil || len(got.Contents) != tc.turns/tc.perRole || len(got.Contents[0].Parts) != tc.perRole {
					b.Fatalf("unexpected generation history: %v", err)
				}
			}
		})
		b.Run("count/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				got, err := countContents(req.Model, req)
				if err != nil || len(got) != tc.turns/tc.perRole || len(got[0].Parts) != tc.perRole {
					b.Fatalf("unexpected count history: %v", err)
				}
			}
		})
	}
}
