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
		name, chat, claude string
		parts              []any
		hasTool            bool
	}{
		{"tool_then_stop", "tool_calls", "tool_use", []any{call, part("visible <EN"), part("D> discarded")}, true},
		{"stop_then_tool", "stop", "stop_sequence", []any{part("visible <EN"), part("D> discarded"), call}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := frame("STOP", tc.parts...)
			newStream := func() <-chan map[string]any {
				ch := make(chan map[string]any, len(tc.parts)+1)
				for _, p := range tc.parts {
					ch <- frame("", p)
				}
				ch <- frame("STOP")
				close(ch)
				return ch
			}
			wantSequence := any(nil)
			if !tc.hasTool {
				wantSequence = "<END>"
			}

			chat := asMap(pickList(OpenAIResponse(v, "fixture", "<END>"), "choices")[0])
			message := pickMap(chat, "message")
			if chat["finish_reason"] != tc.chat || message["content"] != "visible " ||
				(len(pickList(message, "tool_calls")) > 0) != tc.hasTool {
				t.Errorf("unexpected buffered Chat answer: %#v", chat)
			}
			var chatText, chatFinish string
			var chatTool bool
			for ev := range OpenAIStream(newStream(), "fixture", false, "<END>") {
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

			claude := ClaudeResponse(v, "fixture", "<END>")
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
			for ev := range ClaudeStream(newStream(), "fixture", "<END>") {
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
