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

func TestResponsesToolChoiceReceiptKeepsRequiredMode(t *testing.T) {
	s, _ := newTestServer(t, "")
	// Exercise Responses preflight, request conversion and both public
	// encoders over HTTP with a local terminal frame instead of a provider.
	frame := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := s.readCompatGeneration(w, r, application.ResponseShape)
		if !ok {
			return
		}
		req, model, err := s.Service.ResponsesRequestFromObject(r.Context(), raw)
		if err != nil {
			s.writeCompatError(w, r, http.StatusBadRequest, err.Error(), "")
			return
		}
		ctx := application.WithResponsesOptions(r.Context(), application.BuildResponsesOptions(raw, req))
		if !streamRequested(raw) {
			s.writeJSON(w, http.StatusOK, application.ResponsesResponseWithContext(ctx, frame, model))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frames := make(chan map[string]any, 1)
		frames <- frame
		close(frames)
		writer := &sseWriter{w: w}
		for e := range application.ResponsesStreamWithContext(ctx, frames, model) {
			if err := writer.event(e.Event, e.Data); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	for _, tc := range []struct{ name, requested, want string }{
		{"auto", `"auto"`, `"auto"`},
		{"required", `"required"`, `"required"`},
		{"named", `{"type":"function","name":"lookup"}`, `{"name":"lookup","type":"function"}`},
		{"restricted-auto", `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`, `{"mode":"auto","tools":[{"name":"lookup","type":"function"}],"type":"allowed_tools"}`},
		{"none", `"none"`, `"none"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				body := `{"model":"fixture","input":"hello","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"tool_choice":` +
					tc.requested + `,"stream":` + strconv.FormatBool(stream) + `}`
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/responses", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Content-Type", "application/json")
				res, err := server.Client().Do(request)
				if err != nil {
					t.Fatal(err)
				}
				payload, err := io.ReadAll(res.Body)
				res.Body.Close()
				if err != nil || res.StatusCode != http.StatusOK {
					t.Fatalf("HTTP %d (%v): %s", res.StatusCode, err, payload)
				}
				check := func(where string, got json.RawMessage) {
					t.Helper()
					if string(got) != tc.want {
						t.Errorf("%s tool_choice = %s; want %s", where, got, tc.want)
					}
				}
				type receipt struct {
					ToolChoice json.RawMessage `json:"tool_choice"`
				}
				if !stream {
					var got receipt
					if err := json.Unmarshal(payload, &got); err != nil {
						t.Fatal(err)
					}
					check("JSON", got.ToolChoice)
					continue
				}
				var events []string
				for line := range strings.SplitSeq(string(payload), "\n") {
					data, ok := strings.CutPrefix(line, "data: ")
					if !ok {
						continue
					}
					var event struct {
						Type     string
						Response receipt
					}
					if err := json.Unmarshal([]byte(data), &event); err != nil {
						t.Fatal(err)
					}
					events = append(events, event.Type)
					check(event.Type, event.Response.ToolChoice)
				}
				if got := strings.Join(events, ","); got != "response.created,response.in_progress,response.completed" {
					t.Errorf("unexpected events: %s", got)
				}
			}
		})
	}
}
