package application

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Expected values came from the pinned Python implementation, running its
// actual unary converters and consuming its SSE APIs, not from Go's mapping.
func TestPythonCompatFinishMatrix(t *testing.T) {
	data, err := os.ReadFile("testdata/python_compat_finish.tsv")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		row := strings.Split(line, "\t")
		if len(row) != 10 {
			t.Fatalf("invalid fixture %q", line)
		}
		t.Run(strings.Join(row[:3], "/"), func(t *testing.T) {
			var parts []any
			if row[1] != "tool_only" {
				parts = append(parts, map[string]any{"text": "fragment"})
			}
			if row[1] != "text" {
				parts = append(parts, map[string]any{"functionCall": map[string]any{"name": "one", "args": map[string]any{"value": "x"}}})
			}
			c := map[string]any{"content": map[string]any{"role": "model", "parts": parts}}
			if row[0] != "-" {
				c["finishReason"] = row[0]
			}
			frame := map[string]any{"candidates": []any{c}}
			if row[1] == "second_candidate" {
				other := map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": []any{
					map[string]any{"text": "other candidate"}, map[string]any{"functionCall": map[string]any{"name": "other", "args": map[string]any{}}},
				}}}
				frame["candidates"] = []any{c, other}
			}
			var chatFinish, claudeStop string
			var chatCalls, claudeCalls int
			var resp map[string]any
			if row[2] == "unary" {
				choice := asMap(pickList(OpenAIResponseWithContext(t.Context(), frame, "fixture"), "choices")[0])
				chatFinish = pickString(choice, "finish_reason")
				chatCalls = len(pickList(pickMap(choice, "message"), "tool_calls"))
				claude := ClaudeResponseWithContext(t.Context(), frame, "fixture")
				claudeStop = pickString(claude, "stop_reason")
				claudeCalls = countCompatItems(pickList(claude, "content"), "tool_use")
				resp = ResponsesResponseWithContext(t.Context(), frame, "fixture")
			} else {
				src := func() chan map[string]any { ch := make(chan map[string]any, 1); ch <- frame; close(ch); return ch }
				for e := range OpenAIStreamWithContext(t.Context(), src(), "fixture", false) {
					if e.Data["error"] != nil {
						chatFinish = "error"
					}
					for _, raw := range pickList(e.Data, "choices") {
						choice := asMap(raw)
						if f := pickString(choice, "finish_reason"); f != "" {
							chatFinish = f
						}
						chatCalls += len(pickList(pickMap(choice, "delta"), "tool_calls"))
					}
				}
				for e := range ClaudeStreamWithContext(t.Context(), src(), "fixture") {
					switch e.Event {
					case "error":
						claudeStop = "error"
					case "message_delta":
						claudeStop = pickString(pickMap(e.Data, "delta"), "stop_reason")
					case "content_block_start":
						if pickMap(e.Data, "content_block")["type"] == "tool_use" {
							claudeCalls++
						}
					}
				}
				for e := range ResponsesStreamWithContext(t.Context(), src(), "fixture") {
					switch e.Event {
					case "response.completed", "response.incomplete", "response.failed":
						resp = pickMap(e.Data, "response")
					}
				}
			}
			detail := pickString(pickMap(resp, "incomplete_details"), "reason")
			if detail == "" {
				detail = "-"
			}
			got := []string{chatFinish, strconv.Itoa(chatCalls), claudeStop, strconv.Itoa(claudeCalls), pickString(resp, "status"), detail, strconv.Itoa(countCompatItems(pickList(resp, "output"), "function_call"))}
			if !slices.Equal(row[3:], got) {
				t.Errorf("Python %v; Go %v", row[3:], got)
			}
		})
	}
}

func countCompatItems(items []any, kind string) int {
	n := 0
	for _, p := range items {
		if pickString(asMap(p), "type") == kind {
			n++
		}
	}
	return n
}
