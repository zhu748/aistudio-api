package api

import (
	"net/http/httptest"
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
