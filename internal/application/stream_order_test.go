package application

import (
	"context"
	"reflect"
	"testing"
	"time"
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
			frames := make(chan map[string]any, 3)
			frames <- frame(map[string]any{"text": "before ST"})
			frames <- frame(part)
			frames <- frame(map[string]any{"text": "OP after"})
			close(frames)
			var kinds, texts []string
			for event := range ClaudeStream(frames, "fixture", "STOP") {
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

func TestChatPreservesOrderOfMultimodalContent(t *testing.T) {
	body := []byte(`{"model":"gemini-3.8-flash","messages":[
		{"role":"user","content":[{"type":"text","text":"before"},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}},
		{"type":"text","text":"after"}]}
	]}`)
	request, _, err := (&Service{}).OpenAIGeminiRequest(context.Background(), body)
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
			select {
			case <-events:
			case <-time.After(time.Second):
				t.Fatal("adapter did not produce initial event")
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
