package application

import "testing"

// A stop string truncates emitted text, but cannot undo a tool call already
// published to the client. The final reason guides agent tool dispatch.
func TestConfirmedToolFinishBeforeOrAfterStopSequence(t *testing.T) {
	part := func(text string) map[string]any { return map[string]any{"text": text} }
	call := map[string]any{"functionCall": map[string]any{"name": "lookup", "id": "call_fixture"}}
	frame := func(finish string, parts ...any) map[string]any {
		return map[string]any{"candidates": []any{map[string]any{
			"finishReason": finish, "content": map[string]any{"parts": parts},
		}}}
	}
	for _, tc := range []struct {
		name, finish, chat, claude string
		parts                      []any
		hasTool                    bool
	}{
		{"tool_then_stop", "STOP", "tool_calls", "tool_use", []any{call, part("visible <EN"), part("D> discarded")}, true},
		{"stop_then_tool", "STOP", "stop", "stop_sequence", []any{part("visible <EN"), part("D> discarded"), call}, false},
		{"filtered", "SAFETY", "content_filter", "refusal", []any{call, part("visible <EN"), part("D> discarded")}, false},
		{"truncated", "MAX_TOKENS", "length", "max_tokens", []any{part("visible <END> discarded"), call}, false},
		{"unknown", "SAFETY_FUTURE", "length", "max_tokens", []any{call, part("visible <END> discarded")}, false},
		{"empty", "", "length", "max_tokens", []any{part("visible <END> discarded")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := frame(tc.finish, tc.parts...)
			newStream := func() <-chan map[string]any {
				ch := make(chan map[string]any, len(tc.parts)+1)
				for _, p := range tc.parts {
					ch <- frame("", p)
				}
				ch <- frame(tc.finish)
				close(ch)
				return ch
			}
			wantSequence := any(nil)
			if tc.claude == "stop_sequence" {
				wantSequence = "<END>"
			}

			chat := asMap(pickList(OpenAIResponseWithContext(t.Context(), v, "fixture", "<END>"), "choices")[0])
			message := pickMap(chat, "message")
			if chat["finish_reason"] != tc.chat || message["content"] != "visible " ||
				(len(pickList(message, "tool_calls")) > 0) != tc.hasTool {
				t.Errorf("unexpected buffered Chat answer: %#v", chat)
			}
			var chatText, chatFinish string
			var chatTool bool
			for ev := range OpenAIStreamWithContext(t.Context(), newStream(), "fixture", false, "<END>") {
				choice := asMap(pickList(ev.Data, "choices")[0])
				delta := pickMap(choice, "delta")
				chatText += pickString(delta, "content")
				chatTool = chatTool || len(pickList(delta, "tool_calls")) > 0
				if finish := pickString(choice, "finish_reason"); finish != "" {
					chatFinish = finish
				}
			}
			if chatText != "visible " || chatTool != tc.hasTool || chatFinish != tc.chat {
				t.Errorf("streamed Chat text=%q tool=%t finish=%q", chatText, chatTool, chatFinish)
			}

			claude := ClaudeResponseWithContext(t.Context(), v, "fixture", "<END>")
			var claudeText string
			var claudeTool bool
			for _, x := range pickList(claude, "content") {
				block := asMap(x)
				claudeText += pickString(block, "text")
				claudeTool = claudeTool || block["type"] == "tool_use"
			}
			if claude["stop_reason"] != tc.claude || claude["stop_sequence"] != wantSequence ||
				claudeText != "visible " || claudeTool != tc.hasTool {
				t.Errorf("unexpected buffered Claude message: %#v", claude)
			}
			claudeText, claudeTool = "", false
			var claudeFinish, claudeSequence any
			for ev := range ClaudeStreamWithContext(t.Context(), newStream(), "fixture", "<END>") {
				switch ev.Event {
				case "content_block_start":
					claudeTool = claudeTool || pickMap(ev.Data, "content_block")["type"] == "tool_use"
				case "content_block_delta":
					claudeText += pickString(pickMap(ev.Data, "delta"), "text")
				case "message_delta":
					delta := pickMap(ev.Data, "delta")
					claudeFinish = delta["stop_reason"]
					claudeSequence = delta["stop_sequence"]
				}
			}
			if claudeText != "visible " || claudeTool != tc.hasTool || claudeFinish != tc.claude || claudeSequence != wantSequence {
				t.Errorf("streamed Claude text=%q tool=%t finish=%v stop=%v", claudeText, claudeTool, claudeFinish, claudeSequence)
			}
		})
	}
}

func TestResponsesMissingFirstCandidateIsIncomplete(t *testing.T) {
	other := map[string]any{"finishReason": "STOP"}
	for _, candidates := range [][]any{nil, {}, {nil, other}, {"bad", other}, {map[string]any{}, other}} {
		resp := ResponsesResponseWithContext(t.Context(), map[string]any{"candidates": candidates}, "fixture")
		output, _ := resp["output"].([]any)
		if resp["status"] != "incomplete" || pickMap(resp, "incomplete_details")["reason"] != "max_output_tokens" || output == nil || len(output) != 0 {
			t.Errorf("candidates %v: %v", candidates, resp)
		}
	}
}
