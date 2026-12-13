package application

import (
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/requestctx"
)

func TestResponsesParallelTools(t *testing.T) {
	call := func(id string) any {
		return map[string]any{"functionCall": map[string]any{"id": id, "name": "lookup", "args": map[string]any{"id": id}}}
	}
	a, b := call("one"), call("two")
	frame := func(finish string, parts ...any) map[string]any {
		return map[string]any{"candidates": []any{
			map[string]any{"finishReason": finish, "content": map[string]any{"parts": parts}},
			// The adapter exposes only the first candidate.
			map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": []any{a, b}}},
		}, "usageMetadata": map[string]any{"totalTokenCount": 17}}
	}
	for _, tc := range []struct {
		name           string
		parallel       any
		parts          []any
		finish, status string
		calls          int
	}{
		{"default", nil, []any{a, b}, "STOP", "completed", 2},
		{"enabled", true, []any{a, b}, "STOP", "completed", 2},
		{"disabled-empty", false, nil, "STOP", "completed", 0},
		{"disabled-single", false, []any{a}, "STOP", "completed", 1},
		{"disabled-multiple", false, []any{a, b}, "STOP", "failed", 0},
		{"disabled-truncated", false, []any{a, b}, "MAX_TOKENS", "incomplete", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := BuildResponsesOptions(map[string]any{"parallel_tool_calls": tc.parallel}, nil)
			check := func(resp map[string]any, tracker *requestctx.Tracker) {
				t.Helper()
				if resp["status"] != tc.status || resp["parallel_tool_calls"] != (tc.parallel != false) ||
					len(pickList(resp, "output")) != tc.calls || pickMap(resp, "usage")["total_tokens"] != 17 {
					t.Errorf("unexpected response: %v", resp)
				}
				if tc.status == "failed" {
					detail := pickMap(resp, "error")
					if detail["code"] != "server_error" || !strings.Contains(pickString(detail, "message"), "parallel_tool_calls") || tracker.Outcome().ErrorCode != 502 {
						t.Errorf("missing explicit limit failure: %v, history %v", detail, tracker.Outcome())
					}
				} else if resp["error"] != nil || tracker.Outcome().ErrorCode != 0 {
					t.Errorf("unexpected error: %v", resp["error"])
				}
			}
			tracker := requestctx.NewTracker(time.Now())
			ctx := WithResponsesOptions(requestctx.WithTracker(t.Context(), tracker), opts)
			check(ResponsesResponseWithContext(ctx, frame(tc.finish, tc.parts...), "fixture"), tracker)
			// Cover a buffered terminal frame, a split batch ending on a
			// function call and a standalone terminal after all calls.
			for split := 0; split <= len(tc.parts); split++ {
				tracker := requestctx.NewTracker(time.Now())
				ctx := WithResponsesOptions(requestctx.WithTracker(t.Context(), tracker), opts)
				frames := make(chan map[string]any, split+1)
				for _, p := range tc.parts[:split] {
					frames <- frame("", p)
				}
				frames <- frame(tc.finish, tc.parts[split:]...)
				close(frames)
				var terminal string
				added, done := 0, 0
				for event := range ResponsesStreamWithContext(ctx, frames, "fixture") {
					if pickMap(event.Data, "item")["type"] == "function_call" {
						switch event.Event {
						case "response.output_item.added":
							added++
						case "response.output_item.done":
							done++
						}
					}
					if tc.calls == 0 && strings.HasPrefix(event.Event, "response.function_call_arguments.") {
						t.Errorf("exposed callable arguments on %s", tc.status)
					}
					if resp := pickMap(event.Data, "response"); resp != nil {
						if resp["parallel_tool_calls"] != (tc.parallel != false) {
							t.Errorf("wrong flag on %s", event.Event)
						}
						if resp["status"] != "in_progress" {
							if terminal != "" {
								t.Error("duplicate terminal")
							}
							terminal = event.Event
							check(resp, tracker)
						}
					}
				}
				if terminal != "response."+tc.status || added != tc.calls || done != tc.calls {
					t.Errorf("split %d: terminal=%s added=%d done=%d", split, terminal, added, done)
				}
			}
		})
	}
}
