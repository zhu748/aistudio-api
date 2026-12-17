package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/application"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/requestctx"
)

// After a keepalive, HTTP 200 means the SDK decodes a Response, not an
// HTTP error body. JSON and SSE must use the same ResponseError schema.
func TestResponsesLateFailure(t *testing.T) {
	s, _ := newTestServer(t, "")
	s.Settings.StreamHeartbeatInterval = .005
	opts := application.BuildResponsesOptions(map[string]any{
		"model": "fixture", "parallel_tool_calls": false, "metadata": map[string]any{"case": "late"},
	}, nil)
	for _, tc := range []struct {
		status     int
		code, kind string
	}{
		{400, "invalid_prompt", "invalid_request_error"},
		{401, "server_error", "authentication_error"},
		{403, "server_error", "permission_error"},
		{429, "rate_limit_exceeded", "rate_limit_error"},
		{502, "server_error", "api_error"},
		{504, "server_error", "api_error"},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			ctx = application.WithResponsesOptions(ctx, opts)
			for _, late := range []bool{false, true} {
				tracker := requestctx.NewTracker(time.Now())
				r := httptest.NewRequestWithContext(requestctx.WithTracker(ctx, tracker), http.MethodPost, "/v1/responses", nil)
				s.Settings.NonstreamKeepalive = late
				w := &flushNotice{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
				s.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
					if late {
						select {
						case <-w.flushed:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return nil, domain.RequestError(tc.status, "fixture failure")
				}, nil)
				var body struct {
					ID, Object, Model, Status string
					CreatedAt                 int64 `json:"created_at"`
					Parallel                  *bool `json:"parallel_tool_calls"`
					Metadata                  map[string]string
					Output, Tools             []any
					Error                     struct {
						Code          any
						Message, Type string
					}
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if tracker.Outcome().ErrorCode != tc.status || body.Error.Message != "fixture failure" || body.Error.Type != tc.kind {
					t.Errorf("incorrect failure: %+v, history %+v", body, tracker.Outcome())
				}
				if !late {
					if w.Code != tc.status || body.Error.Code != float64(tc.status) || body.ID != "" {
						t.Errorf("early HTTP %d: %s", w.Code, w.Body)
					}
					continue
				}
				if w.Code != 200 || !strings.HasPrefix(body.ID, "resp_") || body.Object != "response" || body.Model != "fixture" ||
					body.Status != "failed" || body.CreatedAt == 0 || body.Error.Code != tc.code ||
					body.Parallel == nil || *body.Parallel || body.Metadata["case"] != "late" || body.Output == nil || len(body.Output) != 0 || body.Tools == nil {
					t.Errorf("late HTTP %d: %s", w.Code, w.Body)
				}
			}
			frames := make(chan map[string]any, 1)
			frames <- map[string]any{"error": map[string]any{"code": tc.status, "message": "fixture failure"}}
			close(frames)
			var terminal string
			for e := range application.ResponsesStreamWithContext(ctx, frames, "fixture") {
				terminal = e.Event
				if e.Event == "response.failed" {
					detail := e.Data["response"].(map[string]any)["error"].(map[string]any)
					if detail["code"] != tc.code || detail["type"] != tc.kind || detail["message"] != "fixture failure" {
						t.Errorf("late SSE: %+v", detail)
					}
				}
			}
			if terminal != "response.failed" {
				t.Errorf("terminal %s", terminal)
			}
		})
	}
}

func TestUnaryEncodingFailure(t *testing.T) {
	s, _ := newTestServer(t, "")
	defer s.StartShutdown()
	s.Settings.StreamHeartbeatInterval = .005
	for _, late := range []bool{false, true} {
		s.Settings.NonstreamKeepalive = late
		tracker := requestctx.NewTracker(time.Now())
		r := httptest.NewRequestWithContext(requestctx.WithTracker(t.Context(), tracker), http.MethodPost, "/v1/responses", nil)
		w := &flushNotice{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
		s.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
			if late {
				select {
				case <-w.flushed:
				case <-time.After(time.Second):
					return nil, context.DeadlineExceeded
				}
			}
			return map[string]any{"unsupported": make(chan int)}, nil
		}, func(m map[string]any) any { return m })
		var got struct {
			Status string
			Error  struct{ Message string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Error.Message == "" || tracker.Outcome().ErrorCode != 500 {
			t.Fatalf("late=%v body=%q error=%v tracker=%+v", late, w.Body, err, tracker.Outcome())
		}
		if (!late && w.Code != 500) || (late && (w.Code != 200 || got.Status != "failed")) {
			t.Errorf("late=%v: HTTP %d, body=%s", late, w.Code, w.Body)
		}
	}
}

func TestClaudeHTTPAndStreamErrors(t *testing.T) {
	for status, kind := range map[int]string{
		400: "invalid_request_error", 401: "authentication_error", 403: "permission_error",
		404: "not_found_error", 413: "request_too_large", 429: "rate_limit_error",
		500: "api_error", 503: "overloaded_error", 529: "overloaded_error",
	} {
		want := map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": "fixture"}}
		err := domain.RequestError(status, "fixture")
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		w := httptest.NewRecorder()
		new(Server).serveUnary(w, r, func(context.Context) (map[string]any, error) { return nil, err }, nil)
		var body map[string]any
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &body) != nil || !reflect.DeepEqual(body, want) {
			t.Errorf("want %d %s, got %d %s", status, kind, w.Code, w.Body)
		}
		frames := make(chan map[string]any, 1)
		frames <- application.StreamFailureFrame(err)
		close(frames)
		var last application.StreamEvent
		failures := 0
		for event := range application.ClaudeStreamWithContext(r.Context(), frames, "fixture") {
			last = event
			if event.Event == "error" {
				failures++
			}
		}
		if failures != 1 || last.Event != "error" || !reflect.DeepEqual(last.Data, want) {
			t.Errorf("SSE %d: %+v", status, last)
		}
	}
}
