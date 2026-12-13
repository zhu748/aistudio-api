package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"aistudioapi/internal/application"
)

// ResponseTextDoneEvent, like ResponseTextDeltaEvent, carries a required
// logprobs array. Statically-typed clients must be able to decode both events.
func TestResponsesTextSSEHasLogprobsArray(t *testing.T) {
	for _, finish := range []string{"STOP", "MAX_TOKENS"} {
		t.Run(finish, func(t *testing.T) {
			frames := make(chan map[string]any, 1)
			frames <- map[string]any{"candidates": []any{map[string]any{
				"content":      map[string]any{"parts": []any{map[string]any{"text": "fixture answer"}}},
				"finishReason": finish,
			}}}
			close(frames)
			w := httptest.NewRecorder()
			stream := &sseWriter{w: w}
			for event := range application.ResponsesStreamWithContext(t.Context(), frames, "fixture") {
				if err := stream.event(event.Event, event.Data); err != nil {
					t.Fatal(err)
				}
			}
			seen := make(map[string]bool)
			for line := range strings.SplitSeq(w.Body.String(), "\n") {
				data, found := strings.CutPrefix(line, "data: ")
				if !found {
					continue
				}
				var item struct {
					Type     string
					Logprobs []json.RawMessage
				}
				if err := json.Unmarshal([]byte(data), &item); err != nil {
					t.Fatal(err)
				}
				if item.Type != "response.output_text.delta" && item.Type != "response.output_text.done" {
					continue
				}
				seen[item.Type] = true
				if item.Logprobs == nil || len(item.Logprobs) != 0 {
					t.Errorf("%s must contain an empty logprobs array when unavailable: %s", item.Type, data)
				}
			}
			if len(seen) != 2 {
				t.Fatalf("missing text events: %v", seen)
			}
		})
	}
}
