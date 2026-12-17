package application

import (
	"slices"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/requestmemory"
)

func TestResponsesImageBoundaries(t *testing.T) {
	const caption = "资料 C:\\"
	const md = "![image](data:image/png;base64,QUJD)"
	image := map[string]any{"inline_data": map[string]any{"data": "QUJD"}}
	audio := map[string]any{"inlineData": map[string]any{"mimeType": "audio/wav", "data": "QUJD"}}
	text := func(s string) any { return map[string]any{"text": s} }
	thought := map[string]any{"thought": true, "text": "summary"}
	call := map[string]any{"functionCall": map[string]any{"name": "lookup"}}
	frame := func(finish string, parts ...any) map[string]any {
		return map[string]any{"candidates": []any{map[string]any{
			"finishReason": finish, "content": map[string]any{"parts": parts},
		}}}
	}
	for _, tc := range []struct {
		name  string
		parts []any
		want  []string
	}{
		{"first", []any{image}, []string{md}},
		{"escaped", []any{text(caption), image}, []string{caption + "\n" + md}},
		{"already-separated", []any{text(caption), text("\n"), image}, []string{caption + "\n" + md}},
		{"mixed", []any{text("a"), audio, text("b"), image, image, text("c")}, []string{"ab\n" + md + "\n" + md + "c"}},
		{"new-items", []any{text(caption), thought, image, call, image}, []string{caption, md, md}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(resp map[string]any) {
				t.Helper()
				var messages []string
				for _, output := range pickList(resp, "output") {
					for _, part := range pickList(asMap(output), "content") {
						messages = append(messages, pickString(asMap(part), "text"))
					}
				}
				if resp["status"] != "completed" || !slices.Equal(messages, tc.want) {
					t.Errorf("got %s %q, want completed %q", resp["status"], messages, tc.want)
				}
			}
			check(ResponsesResponseWithContext(t.Context(), frame("STOP", tc.parts...), "fixture"))
			frames := make(chan map[string]any, len(tc.parts)+1)
			for _, p := range tc.parts {
				frames <- frame("", p)
			}
			frames <- frame("STOP")
			close(frames)
			var pending strings.Builder
			var done []string
			var final map[string]any
			for e := range ResponsesStreamWithContext(t.Context(), frames, "fixture") {
				switch e.Event {
				case "response.output_text.delta":
					pending.WriteString(pickString(e.Data, "delta"))
				case "response.output_text.done":
					if e.Data["text"] != pending.String() {
						t.Errorf("done and deltas differ: %q / %q", e.Data["text"], pending.String())
					}
					done = append(done, pending.String())
					pending.Reset()
				case "response.completed":
					final = pickMap(e.Data, "response")
				}
			}
			if !slices.Equal(done, tc.want) || pending.Len() != 0 {
				t.Errorf("done=%q pending=%q", done, pending.String())
			}
			check(final)
		})
	}
}

func TestResponsesImageDeltaBudget(t *testing.T) {
	const caption = "资料 C:\\"
	const delta = "\n![image](data:image/png;base64,QUJD)"
	for _, tc := range []struct {
		status               string
		size, rejected, code int
		want                 []string
	}{
		{"failed", len(caption) + len(delta) - 1, 1, 503, []string{caption}},
		{"completed", len(caption) + len(delta), 0, 0, []string{caption, delta}},
	} {
		t.Run(tc.status, func(t *testing.T) {
			budget := requestmemory.NewBudget(3 * tc.size)
			mem := requestmemory.NewRequest(budget)
			tracker := requestctx.NewTracker(time.Now())
			ctx := requestctx.WithTracker(mem.Context(t.Context()), tracker)
			frames := make(chan map[string]any, 1)
			frames <- map[string]any{"candidates": []any{map[string]any{
				"finishReason": "STOP", "content": map[string]any{"parts": []any{
					map[string]any{"text": caption}, map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "QUJD"}},
				}},
			}}}
			close(frames)
			var got []string
			var final map[string]any
			for e := range ResponsesStreamWithContext(ctx, frames, "fixture") {
				switch e.Event {
				case "response.output_text.delta":
					got = append(got, pickString(e.Data, "delta"))
				case "response.completed", "response.failed":
					final = pickMap(e.Data, "response")
				}
			}
			want := strings.Join(tc.want, "")
			if !slices.Equal(got, tc.want) || final["status"] != tc.status || budget.Used() != 3*len(want) || budget.Rejections() != tc.rejected || tracker.Outcome().ErrorCode != tc.code {
				t.Errorf("delta=%q status=%v bytes=%d rejections=%d code=%d", got, final["status"], budget.Used(), budget.Rejections(), tracker.Outcome().ErrorCode)
			}
			output := pickList(final, "output")
			if len(output) != 1 {
				t.Fatalf("wrong terminal output: %v", output)
			}
			content := pickList(asMap(output[0]), "content")
			if len(content) != 1 || asMap(content[0])["text"] != want {
				t.Errorf("wrong terminal output: %v", output)
			}
			mem.Close()
			if budget.Used() != 0 {
				t.Errorf("remaining budget: %d", budget.Used())
			}
		})
	}
}
