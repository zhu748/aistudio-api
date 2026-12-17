package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"aistudioapi/internal/application"
)

func TestChatSSEKeepsUnaryInlineImageLineBoundary(t *testing.T) {
	image := func(data string) map[string]any {
		return map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": data}}
	}
	text := func(s string) map[string]any { return map[string]any{"text": s} }
	frame := func(finish string, parts ...any) map[string]any {
		return map[string]any{"candidates": []any{map[string]any{
			"finishReason": finish, "content": map[string]any{"parts": parts},
		}}}
	}
	const first = "![image](data:image/png;base64,QUJD)"
	const second = "![image](data:image/png;base64,REVG)"
	for _, tc := range []struct {
		name  string
		parts []any
		want  string
	}{
		{"first", []any{image("QUJD")}, first},
		{"trailing-newline", []any{text("caption\n"), image("QUJD")}, "caption\n" + first},
		{"mixed", []any{text("cap"), text("tion"), image("QUJD"), image("REVG")}, "caption\n" + first + "\n" + second},
		{"flush-held-stop-prefix", []any{text("caption <EN"), image("QUJD"), text("D> after image")}, "caption <EN\n" + first + "D> after image"},
		{"stop-before-image", []any{text("caption <END>"), image("QUJD")}, "caption "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Exercise the real public response adapters and HTTP writers
			// on loopback, with one synthetic part per streaming frame.
			s := &Server{}
			httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, ok := s.readCompatGeneration(w, r, application.ChatCompletionShape)
				if !ok {
					return
				}
				if !streamRequested(raw) {
					s.writeJSON(w, http.StatusOK, application.OpenAIResponseWithContext(r.Context(),
						frame("STOP", tc.parts...), "fixture", "<END>"))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				frames := make(chan map[string]any, len(tc.parts)+1)
				for _, p := range tc.parts {
					frames <- frame("", p)
				}
				frames <- frame("STOP")
				close(frames)
				sw := &sseWriter{w: w}
				for e := range application.OpenAIStreamWithContext(r.Context(), frames, "fixture", false, "<END>") {
					if err := sw.event(e.Event, e.Data); err != nil {
						return
					}
				}
			}))
			defer httpServer.Close()

			post := func(stream bool, contentType string) string {
				t.Helper()
				body := `{"model":"fixture","messages":[{"role":"user","content":"fixtures"}],"stream":` + strconv.FormatBool(stream) + "}"
				res, err := httpServer.Client().Post(httpServer.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				payload, err := io.ReadAll(res.Body)
				if err != nil || res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), contentType) {
					t.Fatalf("HTTP %d (%v): %s", res.StatusCode, err, payload)
				}
				return string(payload)
			}
			decode := func(data string, streamed bool) (string, string) {
				t.Helper()
				var result struct {
					Choices []struct {
						Message, Delta struct{ Content string }
						FinishReason   string `json:"finish_reason"`
					}
				}
				if err := json.Unmarshal([]byte(data), &result); err != nil || len(result.Choices) != 1 {
					t.Fatalf("decode %q: %v", data, err)
				}
				choice := result.Choices[0]
				if streamed {
					return choice.Delta.Content, choice.FinishReason
				}
				return choice.Message.Content, choice.FinishReason
			}

			if content, reason := decode(post(false, "application/json"), false); content != tc.want || reason != "stop" {
				t.Fatalf("chat JSON content=%q finish=%q, want %q/stop", content, reason, tc.want)
			}
			var content strings.Builder
			var finishReason string
			for line := range strings.SplitSeq(post(true, "text/event-stream"), "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					delta, finish := decode(data, true)
					content.WriteString(delta)
					if finish != "" {
						finishReason = finish
					}
				}
			}
			if content.String() != tc.want || finishReason != "stop" {
				t.Fatalf("chat SSE content=%q finish=%q, want %q/stop", content.String(), finishReason, tc.want)
			}
		})
	}
}
