package application

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/signatures"
)

func TestClaudeStopMatchingRespectsContentBlockBoundaries(t *testing.T) {
	for kind, part := range map[string]map[string]any{
		"thinking": {"thought": true, "text": "consider options"},
		"tool_use": {"functionCall": map[string]any{"name": "lookup", "id": "toolu_fixture"}},
	} {
		t.Run(kind, func(t *testing.T) {
			frame := func(part map[string]any) map[string]any {
				return map[string]any{"candidates": []any{map[string]any{
					"content": map[string]any{"parts": []any{part}},
				}}}
			}
			frames := make(chan map[string]any, 4)
			frames <- frame(map[string]any{"text": "before ST"})
			frames <- frame(part)
			frames <- frame(map[string]any{"text": "OP after"})
			frames <- map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}}}
			close(frames)
			var kinds, texts []string
			for event := range ClaudeStreamWithContext(t.Context(), frames, "fixture", "STOP") {
				switch event.Event {
				case "content_block_start":
					kinds = append(kinds, pickString(pickMap(event.Data, "content_block"), "type"))
					texts = append(texts, "")
				case "content_block_delta":
					delta := pickMap(event.Data, "delta")
					if pickString(delta, "type") == "text_delta" {
						idx, _ := asInt(event.Data["index"])
						texts[idx] += pickString(delta, "text")
					}
				case "message_delta":
					if pickString(pickMap(event.Data, "delta"), "stop_reason") == "stop_sequence" {
						t.Fatal("stop sequence matched text across distinct content blocks")
					}
				}
			}
			if !reflect.DeepEqual(kinds, []string{"text", kind, "text"}) ||
				!reflect.DeepEqual(texts, []string{"before ST", "", "OP after"}) {
				t.Fatalf("got block types=%v text=%q", kinds, texts)
			}
		})
	}
}

func TestChatStopDoesNotPublishLaterParts(t *testing.T) {
	makeFrame := func(finish string, parts ...any) map[string]any {
		return map[string]any{"candidates": []any{map[string]any{
			"finishReason": finish, "content": map[string]any{"parts": parts},
		}}}
	}
	first := makeFrame("", map[string]any{"text": "public <EN"})
	last := makeFrame("MAX_TOKENS", map[string]any{"text": "D>private"},
		map[string]any{"text": "private thought", "thought": true},
		map[string]any{"functionCall": map[string]any{"name": "unreachable"}})
	unary := makeFrame("MAX_TOKENS", map[string]any{"text": "public <END>private"},
		map[string]any{"text": "private thought", "thought": true},
		map[string]any{"functionCall": map[string]any{"name": "unreachable"}})
	response := OpenAIResponseWithContext(t.Context(), unary, "fixture", "<END>")
	choice := asMap(pickList(response, "choices")[0])
	if got := pickMap(choice, "message"); got["content"] != "public " || got["reasoning_content"] != nil || got["tool_calls"] != nil || choice["finish_reason"] != "length" {
		t.Fatalf("unary response leaked stop suffix or changed upstream status: %#v", choice)
	}
	frames := make(chan map[string]any, 2)
	frames <- first
	frames <- last
	close(frames)
	var text, finish string
	for event := range OpenAIStreamWithContext(t.Context(), frames, "fixture", false, "<END>") {
		choice := asMap(pickList(event.Data, "choices")[0])
		delta := pickMap(choice, "delta")
		if delta["reasoning_content"] != nil || delta["tool_calls"] != nil {
			t.Fatalf("stream published parts after the stop: %#v", delta)
		}
		text += pickString(delta, "content")
		if value := pickString(choice, "finish_reason"); value != "" {
			finish = value
		}
	}
	if text != "public " || finish != "length" {
		t.Fatalf("stream did not match unary: %q, %q", text, finish)
	}
}

func TestChatStopPrefixIsFlushedBeforeATool(t *testing.T) {
	frame := map[string]any{"candidates": []any{map[string]any{
		"content": map[string]any{"parts": []any{
			map[string]any{"text": "first <EN"},
			map[string]any{"functionCall": map[string]any{"name": "lookup"}},
			map[string]any{"text": "D> last"},
		}},
		"finishReason": "STOP",
	}}}
	frames := make(chan map[string]any, 1)
	frames <- frame
	close(frames)
	var sequence []string
	for event := range OpenAIStreamWithContext(t.Context(), frames, "fixture", false, "<END>") {
		delta := pickMap(asMap(pickList(event.Data, "choices")[0]), "delta")
		if text := pickString(delta, "content"); text != "" {
			sequence = append(sequence, text)
		}
		if delta["tool_calls"] != nil {
			sequence = append(sequence, "tool")
		}
	}
	if !reflect.DeepEqual(sequence, []string{"first ", "<EN", "tool", "D> last"}) {
		t.Fatalf("stop prefix crossed the tool boundary: %q", sequence)
	}
	response := OpenAIResponseWithContext(t.Context(), frame, "fixture", "<END>")
	choice := asMap(pickList(response, "choices")[0])
	if msg := pickMap(choice, "message"); msg["content"] != "first <END> last" || msg["tool_calls"] == nil || choice["finish_reason"] != "tool_calls" {
		t.Fatalf("unary stop crossed the tool boundary: %#v", choice)
	}
}

func TestCompatibilityAdaptersHandleHeldStopPrefixOnStreamFailure(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		newFrames := func() <-chan map[string]any {
			frames := make(chan map[string]any, 2)
			frames <- map[string]any{"candidates": []any{map[string]any{
				"content": map[string]any{"parts": []any{map[string]any{"text": "first <EN"}}},
			}}}
			if interrupted {
				frames <- StreamFailureFrame(context.DeadlineExceeded)
			} else {
				frames <- map[string]any{"error": map[string]any{"code": 504, "message": "upstream ended early"}}
			}
			close(frames)
			return frames
		}
		wantText := "first <EN"
		if interrupted {
			wantText = "first "
		}
		var text string
		var chatError bool
		for event := range OpenAIStreamWithContext(t.Context(), newFrames(), "fixture", false, "<END>") {
			if event.Data["error"] != nil {
				chatError = true
				continue
			}
			choice := asMap(pickList(event.Data, "choices")[0])
			if choice["finish_reason"] != nil {
				t.Fatalf("chat stream reported a successful finish: %#v", choice)
			}
			text += pickString(pickMap(choice, "delta"), "content")
		}
		if !chatError || text != wantText {
			t.Fatalf("chat error interrupted=%t, text=%q error=%t", interrupted, text, chatError)
		}
		text = ""
		var kinds []string
		for event := range ClaudeStreamWithContext(t.Context(), newFrames(), "fixture", "<END>") {
			kinds = append(kinds, event.Event)
			if event.Event == "content_block_delta" {
				text += pickString(pickMap(event.Data, "delta"), "text")
			}
		}
		if text != wantText || kinds[len(kinds)-1] != "error" || (!interrupted && kinds[len(kinds)-2] != "content_block_stop") {
			t.Fatalf("Claude error interrupted=%t, text=%q events=%v", interrupted, text, kinds)
		}
	}
}

func TestCompatibilityToolCallsRequireConfirmedFinish(t *testing.T) {
	frame := func(finish string, parts ...any) map[string]any {
		return map[string]any{"candidates": []any{map[string]any{
			"finishReason": finish, "content": map[string]any{"parts": parts},
		}}}
	}
	tool := map[string]any{
		"functionCall":     map[string]any{"name": "fixture_lookup", "id": "fixture-call"},
		"thoughtSignature": "Zml4dHVyZS1zaWduYXR1cmU=",
	}
	text := map[string]any{"text": "visible"}
	for _, finish := range []string{"STOP", "MAX_TOKENS", "SAFETY", "FUTURE_REASON"} {
		t.Run(finish, func(t *testing.T) {
			wantTool := finish == "STOP"
			check := func(protocol string, value any) {
				t.Helper()
				body, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(body), "fixture_lookup") != wantTool || !strings.Contains(string(body), "visible") {
					t.Fatalf("%s output with finish %s: %s", protocol, finish, body)
				}
			}
			unary := frame(finish, tool, text)
			check("chat unary", OpenAIResponseWithContext(t.Context(), unary, "fixture"))
			check("Claude unary", ClaudeResponseWithContext(t.Context(), unary, "fixture"))
			check("Responses unary", ResponsesResponseWithContext(t.Context(), unary, "fixture"))
			for name, adapter := range map[string]func(context.Context, <-chan map[string]any) <-chan StreamEvent{
				"openai": func(ctx context.Context, in <-chan map[string]any) <-chan StreamEvent {
					return OpenAIStreamWithContext(ctx, in, "fixture", false)
				},
				"claude": func(ctx context.Context, in <-chan map[string]any) <-chan StreamEvent {
					return ClaudeStreamWithContext(ctx, in, "fixture")
				},
				"responses": func(ctx context.Context, in <-chan map[string]any) <-chan StreamEvent {
					return ResponsesStreamWithContext(ctx, in, "fixture")
				},
			} {
				trace := signatures.NewTrace(name)
				ctx := requestctx.WithTrace(t.Context(), trace)
				in := make(chan map[string]any, 3)
				in <- frame("", tool)
				in <- frame("", text)
				in <- frame(finish)
				close(in)
				var events []map[string]any
				for event := range adapter(ctx, in) {
					events = append(events, event.Data)
				}
				check(name, events)
				out := pickMap(trace.ToDict(), "client_out")
				wantSent, wantDropped := 0, 1
				if wantTool {
					wantSent, wantDropped = 1, 0
				}
				if out["total_sigs"] != wantSent || out["dropped"] != wantDropped {
					t.Fatalf("%s traced withheld tool signatures as published: %#v", name, out)
				}
			}
		})
	}
}

func TestChatPreservesOrderOfMultimodalContent(t *testing.T) {
	body := []byte(`{"model":"gemini-3.8-flash","messages":[
		{"role":"user","content":[{"type":"text","text":"before"},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}},
		{"type":"text","text":"after"}]}
	]}`)
	request, _, err := (&Service{}).OpenAIRequestFromObject(context.Background(), mustCompatObject(t, body))
	if err != nil {
		t.Fatal(err)
	}
	parts := request.Contents[0].Parts
	if len(parts) != 3 || parts[0]["text"] != "before" || parts[1]["inlineData"] == nil || parts[2]["text"] != "after" {
		t.Fatalf("content order changed: %+v", parts)
	}
}

func TestCompatAdaptersReturnWhenCanceledWhileWaitingForInput(t *testing.T) {
	adapters := map[string]func(context.Context, <-chan map[string]any) <-chan StreamEvent{
		"chat": func(ctx context.Context, input <-chan map[string]any) <-chan StreamEvent {
			return OpenAIStreamWithContext(ctx, input, "mock", false)
		},
		"claude": func(ctx context.Context, input <-chan map[string]any) <-chan StreamEvent {
			return ClaudeStreamWithContext(ctx, input, "mock")
		},
		"responses": func(ctx context.Context, input <-chan map[string]any) <-chan StreamEvent {
			return ResponsesStreamWithContext(ctx, input, "mock")
		},
	}
	for name, adapt := range adapters {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			events := adapt(ctx, nil)
			// Claude's start usage comes from its first publishable frame. A nil
			// input never supplies one; cancellation must still close the adapter.
			if name != "claude" {
				select {
				case <-events:
				case <-time.After(time.Second):
					t.Fatal("adapter did not produce initial event")
				}
			}
			cancel()
			deadline := time.NewTimer(time.Second)
			defer deadline.Stop()
			for {
				select {
				case _, ok := <-events:
					if !ok {
						return
					}
				case <-deadline.C:
					t.Fatal("canceled adapter kept waiting for upstream")
				}
			}
		})
	}
}

func TestChatSingleToolCallStopPreviewKeepsThoughtBoundaries(t *testing.T) {
	frame := func(finish string, parts ...any) map[string]any {
		return map[string]any{"candidates": []any{map[string]any{
			"finishReason": finish, "content": map[string]any{"parts": parts},
		}}}
	}
	text := func(text string) map[string]any { return map[string]any{"text": text} }
	call := map[string]any{"functionCall": map[string]any{"name": "lookup"}}
	const visible = "Visible. "

	const signature = "Zml4dHVyZS1zaWduYXR1cmU="
	for _, tc := range []struct {
		name                          string
		thought                       map[string]any
		unaryBoundary, streamBoundary bool
	}{
		{"no-text-field", map[string]any{"thought": true}, false, false},
		{"empty", map[string]any{"thought": true, "text": ""}, false, false},
		{"signature-only", map[string]any{"thought": true, "text": "", "thoughtSignature": signature}, true, false},
		{"visible", map[string]any{"thought": true, "text": "thinking"}, true, true},
		{"signed-visible", map[string]any{"thought": true, "text": "thinking", "thoughtSignature": signature}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := []any{text(visible + "<EN"), tc.thought, text("D> after thought"), call, call}
			stops := []string{"<END>"}
			// Unary preview and projection must agree. An empty thought
			// separates text only when it carries a signature.
			tracker := requestctx.NewTracker(time.Now())
			ctx := requestctx.WithTracker(t.Context(), tracker)
			result := frame("STOP", parts...)
			err := ValidateSingleChatToolCall(ctx, result, stops)
			response := OpenAIResponseWithContext(t.Context(), result, "fixture", stops...)
			message := pickMap(asMap(pickList(response, "choices")[0]), "message")
			if tc.unaryBoundary {
				if err == nil || tracker.Outcome().ErrorCode != 502 || message["content"] != visible+"<END> after thought" || len(pickList(message, "tool_calls")) != 2 {
					t.Fatalf("unary thought boundary lost: %v, status %d, message %v", err, tracker.Outcome().ErrorCode, message)
				}
			} else if err != nil || tracker.Outcome().ErrorCode != 0 || message["content"] != visible || message["tool_calls"] != nil || message["reasoning_content"] != nil {
				t.Fatalf("empty thought split the unary stop: %v, status %d, message %v", err, tracker.Outcome().ErrorCode, message)
			}

			// Streaming separates text parts only when a thought emitted
			// visible text. It must not reject calls hidden behind a stop.
			frames := make(chan map[string]any, len(parts)+1)
			for _, p := range parts {
				frames <- frame("", p)
			}
			frames <- frame("STOP")
			close(frames)
			tracker = requestctx.NewTracker(time.Now())
			ctx = WithSingleChatToolCall(requestctx.WithTracker(t.Context(), tracker))
			var gotText, gotFinish string
			errors := 0
			for event := range OpenAIStreamWithContext(ctx, frames, "fixture", false, stops...) {
				if event.Data["error"] != nil {
					errors++
					continue
				}
				choice := asMap(pickList(event.Data, "choices")[0])
				delta := pickMap(choice, "delta")
				if delta["tool_calls"] != nil {
					t.Fatalf("preview published calls across a stop or published part of a rejected batch: %v", delta)
				}
				gotText += pickString(delta, "content")
				if finish := pickString(choice, "finish_reason"); finish != "" {
					gotFinish = finish
				}
			}
			if !tc.streamBoundary {
				if errors != 0 || gotText != visible || gotFinish != "stop" || tracker.Outcome().ErrorCode != 0 {
					t.Fatalf("an invisible thought changed the stream stop: text=%q finish=%q error count=%d", gotText, gotFinish, errors)
				}
			} else if errors != 1 || gotText != visible+"<END> after thought" || gotFinish != "" || tracker.Outcome().ErrorCode != 502 {
				t.Fatalf("displayed reasoning did not separate text: text=%q finish=%q error count=%d", gotText, gotFinish, errors)
			}
		})
	}
}

func TestStopSequencePriorityAndPreview(t *testing.T) {
	const text = "ok!结束了"
	for cut := 0; cut <= len(text); cut++ {
		b := NewStopSequenceBuffer([]string{"", "结束了", "束", "结束", "结束"})
		got := b.Feed(text[:cut], false)
		preview := *b
		if tail := preview.Feed(text[cut:], true); got+tail != "ok!" || preview.Hit() != "结束" {
			t.Fatalf("cut %d: preview %q, hit %q", cut, got+tail, preview.Hit())
		}
		if cut < len("ok!结束") && (b.Matched() || got+b.Flush() != text[:cut]) {
			t.Fatalf("cut %d: preview consumed the live prefix", cut)
		}
		if preview.Feed("!", true) != "" || preview.Flush() != "" {
			t.Fatalf("cut %d: emitted text after stop", cut)
		}
	}
}
