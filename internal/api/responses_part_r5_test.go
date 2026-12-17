package api

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"aistudioapi/internal/application"
)

func TestResponsesOutputTextPartWireShape(t *testing.T) {
	type part struct {
		Type        string
		Text        string
		Annotations []json.RawMessage
		Logprobs    []json.RawMessage
	}
	type item struct {
		Content []part
	}
	type response struct {
		Output []item
	}
	check := func(where string, p part, wantText string) {
		t.Helper()
		if p.Type != "output_text" || p.Text != wantText || p.Annotations == nil || len(p.Annotations) != 0 || p.Logprobs == nil || len(p.Logprobs) != 0 {
			t.Errorf("%s text part = %#v", where, p)
		}
	}
	frame := map[string]any{"candidates": []any{map[string]any{
		"content":      map[string]any{"parts": []any{map[string]any{"text": "fixture answer"}}},
		"finishReason": "STOP",
	}}}

	// Use the same JSON and SSE writers as the public route, with finished
	// synthetic frames instead of connecting to the provider.
	s, _ := newTestServer(t, "admin-fixture")
	unary := httptest.NewRecorder()
	s.writeJSON(unary, 200, application.ResponsesResponseWithContext(t.Context(), frame, "fixture"))
	var decoded response
	if err := json.Unmarshal(unary.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Output) != 1 || len(decoded.Output[0].Content) != 1 {
		t.Fatalf("unexpected unary output %s", unary.Body)
	}
	check("unary", decoded.Output[0].Content[0], "fixture answer")

	frames := make(chan map[string]any, 1)
	frames <- frame
	close(frames)
	w := httptest.NewRecorder()
	stream := &sseWriter{w: w}
	for event := range application.ResponsesStreamWithContext(t.Context(), frames, "fixture") {
		if err := stream.event(event.Event, event.Data); err != nil {
			t.Fatal(err)
		}
	}
	var seen []string
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var e struct {
			Type     string
			Part     part
			Item     item
			Response response
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatal(err)
		}
		switch e.Type {
		case "response.content_part.added":
			check(e.Type, e.Part, "")
		case "response.content_part.done":
			check(e.Type, e.Part, "fixture answer")
		case "response.output_item.done":
			if len(e.Item.Content) != 1 {
				t.Fatalf("unexpected item: %s", data)
			}
			check(e.Type, e.Item.Content[0], "fixture answer")
		case "response.completed":
			if len(e.Response.Output) != 1 || len(e.Response.Output[0].Content) != 1 {
				t.Fatalf("unexpected terminal response: %s", data)
			}
			check(e.Type, e.Response.Output[0].Content[0], "fixture answer")
		default:
			continue
		}
		seen = append(seen, e.Type)
	}
	want := []string{"response.content_part.added", "response.content_part.done", "response.output_item.done", "response.completed"}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("part-event order = %v, want %v", seen, want)
	}
}
