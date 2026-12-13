package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestSSEEventBufferPreservesFramesAndDropsOutliers(t *testing.T) {
	w := httptest.NewRecorder()
	sw := &sseWriter{w: w}
	first := map[string]string{"delta": "<tag>&\nline"}
	if err := sw.event("fixture.delta", first); err != nil {
		t.Fatal(err)
	}
	if err := sw.event("encoding-error", make(chan int)); err == nil {
		t.Fatal("accepted a non-JSON payload")
	}
	if err := sw.write(sseCommentHeartbeat); err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("a", maxRetainedSSEFrame*2)
	if err := sw.event("", map[string]string{"delta": large}); err != nil {
		t.Fatal(err)
	}
	if sw.frame.Cap() > maxRetainedSSEFrame {
		t.Fatal("large event retained after write")
	}
	if err := sw.event("fixture.done", map[string]bool{"complete": true}); err != nil {
		t.Fatal(err)
	}
	want := "event: fixture.delta\ndata: {\"delta\":\"<tag>&\\nline\"}\n\n" +
		sseCommentHeartbeat + "data: {\"delta\":\"" + large + "\"}\n\n" +
		"event: fixture.done\ndata: {\"complete\":true}\n\n"
	if w.Body.String() != want {
		t.Fatal("event bytes or boundaries changed")
	}
}

// Every exact frame has one owner even when the encoder's temporary
// storage is reused by subsequent events. The replay cursor counts events,
// not the number of socket writes used to deliver the original.
func TestModelEventReplayOwnsCompleteRecords(t *testing.T) {
	s, _ := newTestServer(t, "")
	defer s.StartShutdown()
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	req.Header.Set("X-AIStudio-Run-Key", "71000000-0000-4000-8000-000000000019")
	w := httptest.NewRecorder()
	large := strings.Repeat("x", maxRetainedSSEFrame*4)
	s.middleware(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		out.Header().Set("Content-Type", "text/event-stream")
		sw := &sseWriter{w: out}
		for _, text := range []string{"start", large, "end"} {
			if err := sw.eventWithKind("response.output_text.delta", map[string]string{"delta": text}, contentSSEFrame); err != nil {
				t.Fatal(err)
			}
		}
		if err := sw.eventWithKind("response.completed", map[string]string{"type": "response.completed"}, terminalSSEFrame); err != nil {
			t.Fatal(err)
		}
	})).ServeHTTP(w, req)
	frames := strings.SplitAfter(w.Body.String(), "\n\n")
	if len(frames) != 5 || !strings.Contains(frames[1], large) {
		t.Fatal("incomplete original stream")
	}
	for cursor := 0; cursor < 4; cursor++ {
		get := httptest.NewRequest("GET", "/v1/request-resume?after="+strconv.Itoa(cursor), nil)
		get.Header = req.Header.Clone()
		replay := httptest.NewRecorder()
		s.Handler().ServeHTTP(replay, get)
		if replay.Code != 200 || replay.Body.String() != strings.Join(frames[cursor:], "") {
			t.Errorf("incorrect replay at event %d, status %d", cursor, replay.Code)
		}
	}
	row, ok := s.History.Get(w.Header().Get("X-Request-ID"))
	if !ok || row.DeliveryState != "delivered" {
		t.Errorf("unexpected delivery: %q", row.DeliveryState)
	}
}
