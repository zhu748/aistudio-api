package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestResumeSSEMixedLineEndingsAcrossWrites(t *testing.T) {
	first := "event: update\r\ndata: first\r\n\n"
	second := "data: second\n\r\n"
	ping := ": ping\r\n\r\n"
	tail := "data: unfinished"
	input := ping + first + "\n" + second + tail
	for split := 0; split <= len(input); split++ {
		reg := newResumeRegistry()
		run := resumeRun{isSSE: true}
		if !run.recordSSELocked(reg, []byte(input[:split])) ||
			!run.recordSSELocked(reg, []byte(input[split:])) {
			t.Fatalf("split %d: unexpected replay budget failure", split)
		}
		if len(run.records) != 2 || string(run.records[0].data) != first || string(run.records[1].data) != second {
			t.Fatalf("split %d: wrong records: %+v", split, run.records)
		}
		if string(run.partial) != tail || run.bytes != len(first)+len(second)+len(tail) || reg.bytes != run.bytes {
			t.Fatalf("split %d: wrong tail or accounting: %q, run=%d registry=%d", split, run.partial, run.bytes, reg.bytes)
		}
	}
}

func TestResumeRejectsAttachmentAfterDeadlineEvenWithPriorLookup(t *testing.T) {
	srv, _ := newTestServer(t, "")
	reg := srv.resumes
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run, _ := reg.create(reg.ownerMAC("sk-test-key"), reg.runMAC("test-key"), "req-expired", cancel, time.Second, nil)
	if run == nil {
		t.Fatal("run registration failed")
	}
	// Simulate a GET that found the run before its expiry timer ran.
	run.headersSet, run.finished = true, true
	run.expiresAt = time.Now().Add(-time.Second)
	req := httptest.NewRequest(http.MethodGet, "/v1/request-resume", nil)
	rec := httptest.NewRecorder()
	srv.serveResume(rec, req, run, 0, true)
	if rec.Code != http.StatusGone || run.attachment != nil {
		t.Fatalf("expired run accepted an attachment: status=%d", rec.Code)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("rejected attachment unexpectedly cancelled the producer")
	}
}

type flushNotice struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (w *flushNotice) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func TestResumeTakeoverFencesBothPreviousWriters(t *testing.T) {
	srv, _ := newTestServer(t, "")
	const key = "31000000-0000-4000-8000-000000000000"
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("x-aistudio-run-key", key)
	req.Header.Set("Authorization", "Bearer sk-test-key")
	original := httptest.NewRecorder()
	producer, ctx, status := srv.beginResumeRun(original, req, req.Context(), "req_takeover")
	if producer == nil || status != 0 {
		t.Fatalf("create status=%d", status)
	}
	producer.Header().Set("Content-Type", "text/event-stream")
	_, _ = producer.Write([]byte("data: first\n\n"))
	h := srv.Handler()
	attach := func(query string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/request-resume?"+query, nil)
		r.Header.Set("x-aistudio-run-key", key)
		r.Header.Set("Authorization", "Bearer sk-test-key")
		return r
	}
	for _, tc := range []struct {
		query string
		code  int
	}{
		{"after=1", 409},
		{"after=99&replace=1", 400},
		{"replace=0", 400},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, attach(tc.query))
		if w.Code != tc.code {
			t.Fatalf("%s: got %d %s", tc.query, w.Code, w.Body)
		}
	}
	if producer.attachment.Err() != nil {
		t.Fatal("invalid takeover detached the original writer")
	}
	startSubscriber := func() (*flushNotice, <-chan struct{}) {
		t.Helper()
		w := &flushNotice{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(w, attach("after=1&replace=1"))
		}()
		select {
		case <-w.flushed:
		case <-time.After(2 * time.Second):
			t.Fatal("subscriber did not receive headers")
		}
		return w, done
	}
	first, firstDone := startSubscriber()
	second, secondDone := startSubscriber()
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("old GET subscriber was not released")
	}
	if ctx.Err() != nil {
		t.Fatalf("takeover stopped the original generation: %v", ctx.Err())
	}
	if _, err := producer.Write([]byte("data: second\n\n")); err != nil {
		t.Fatal(err)
	}
	srv.endResumeRun(producer)
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("new GET subscriber did not receive the completed response")
	}
	if got := original.Body.String(); got != "data: first\n\n" {
		t.Fatalf("original continued to write after takeover: %q", got)
	}
	if first.Body.Len() != 0 || second.Body.String() != "data: second\n\n" {
		t.Fatalf("previous and current replay writers: %q and %q", first.Body, second.Body)
	}
}

func TestResumeGraceStartsAfterTheLastSubscriberLeaves(t *testing.T) {
	srv, _ := newTestServer(t, "")
	const key = "31000000-0000-4000-8000-000000000001"
	reg := srv.resumes
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attached, detach := context.WithCancel(context.Background())
	initial := &resumeAttachment{Context: attached, cancel: detach}
	grace := 40 * time.Millisecond
	run, _ := reg.create(reg.ownerMAC("sk-test-key"), reg.runMAC(key), "req_grace", cancel, grace, initial)
	run.isSSE, run.headersSet = true, true
	follower, stop := context.WithCancel(context.Background())
	defer stop()
	r := httptest.NewRequest(http.MethodGet, "/v1/request-resume?replace=1", nil).WithContext(follower)
	r.Header.Set("Authorization", "Bearer sk-test-key")
	r.Header.Set("x-aistudio-run-key", key)
	w := &flushNotice{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(w, r)
	}()
	select {
	case <-w.flushed:
	case <-time.After(2 * time.Second):
		t.Fatal("follower never attached")
	}
	run.detach(reg, initial)
	select {
	case <-ctx.Done():
		t.Fatal("old attachment canceled a run with a live subscriber")
	case <-time.After(2 * grace):
	}
	stop()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("run was not canceled after the last subscriber left")
	}
	<-done
	if strings.Contains(w.Body.String(), "data:") {
		t.Fatalf("empty producer emitted unexpected replay: %q", w.Body)
	}
}

func TestClaudeResumeCursorIncludesDataPings(t *testing.T) {
	srv, _ := newTestServer(t, "")
	const key = "31000000-0000-4000-8000-000000000002"
	post := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	post.Header.Set("X-AIStudio-Run-Key", key)
	post.Header.Set("Authorization", "Bearer sk-test-key")
	original, _, status := srv.beginResumeRun(httptest.NewRecorder(), post, post.Context(), "req_claude_resume")
	if original == nil || status != 0 {
		t.Fatalf("create status = %d", status)
	}
	original.Header().Set("Content-Type", "text/event-stream")
	const first = "event: message_start\ndata: {\"type\":\"message_start\"}\n\n"
	const ping = "event: ping\r\ndata: {\"type\":\"ping\"}\r\n\r\n"
	const next = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n"
	for _, chunk := range []string{first + ping[:len(ping)-1], ping[len(ping)-1:] + ": keepalive\n\n" + next} {
		if _, err := original.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	srv.endResumeRun(original)
	for cursor, want := range map[string]string{"1": ping + next, "2": next} {
		get := httptest.NewRequest(http.MethodGet, "/v1/request-resume?after="+cursor, nil)
		get.Header = post.Header.Clone()
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, get)
		if response.Code != 200 || response.Body.String() != want {
			t.Fatalf("after=%s: received %d %q, want %q", cursor, response.Code, response.Body, want)
		}
	}
}

func TestShutdownReleasesLongLivedRequests(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	t.Cleanup(srv.StartShutdown)
	const key = "31000000-0000-4000-8000-000000000003"
	handler := srv.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: partial\n\n"))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	post := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-fixture","stream":true}`))
	post.Header.Set("X-AIStudio-Run-Key", key)
	post.Header.Set("Authorization", "Bearer sk-test-key")
	logs := httptest.NewRequest(http.MethodGet, "/api/logs/stream", nil)
	logs.Header.Set("Authorization", "Bearer admin-fixture")

	start := func(h http.Handler, r *http.Request) (*flushNotice, <-chan struct{}) {
		t.Helper()
		w := &flushNotice{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(w, r)
		}()
		select {
		case <-w.flushed:
		case <-time.After(2 * time.Second):
			t.Fatal("stream did not start")
		}
		return w, done
	}
	response, producerDone := start(handler, post)
	_, logDone := start(srv.Handler(), logs)
	srv.StartShutdown()
	for _, done := range []<-chan struct{}{producerDone, logDone} {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("stream did not stop during shutdown")
		}
	}

	row, ok := srv.History.Get(response.Header().Get("x-request-id"))
	if !ok || row.StatusCode != http.StatusOK || row.Result != "cancelled" {
		t.Fatalf("history after cancelling an already-started response: status=%d result=%s found=%t", row.StatusCode, row.Result, ok)
	}
	newPost := httptest.NewRequest(http.MethodPost, post.URL.Path, strings.NewReader(`{"model":"gemini-fixture"}`))
	newPost.Header = post.Header.Clone()
	newPost.Header.Set("X-AIStudio-Run-Key", "31000000-0000-4000-8000-000000000004")
	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, newPost)
	if refused.Code != http.StatusServiceUnavailable {
		t.Fatalf("shutdown admitted another resumable request: %d", refused.Code)
	}
}

func TestResumeHeartbeatDoesNotExhaustAFullJournal(t *testing.T) {
	reg := newResumeRegistry()
	owner := reg.ownerMAC("fixture")
	other, _ := reg.create(owner, reg.runMAC("unary"), "req_unary", nil, time.Second, nil)
	stream, _ := reg.create(owner, reg.runMAC("stream"), "req_stream", nil, time.Second, nil)
	stream.isSSE = true
	if !other.recordWrite(reg, make([]byte, resumeOwnerBytes)) {
		t.Fatal("a response at the exact owner budget should fit")
	}
	if !stream.recordWrite(reg, []byte(": keepalive\n\n")) || stream.broken {
		t.Fatal("an SSE comment discarded a journal at the byte limit")
	}
	if stream.recordWrite(reg, []byte("data: useful\n\n")) || !stream.broken || other.broken {
		t.Fatal("only the journal that goes over the budget should be discarded")
	}
}
