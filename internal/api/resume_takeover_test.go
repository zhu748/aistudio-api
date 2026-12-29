package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/history"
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
	producer, ctx, status := srv.beginResumeRun(original, req, req.Context(), "req_takeover", time.Now())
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
		{"after=%ZZ", 400},
		{"replace=%ZZ", 400},
		{"after=1;ignored=1", 400},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, attach(tc.query))
		if w.Code != tc.code {
			t.Fatalf("%s: got %d %s", tc.query, w.Code, w.Body)
		}
		if tc.code == http.StatusConflict {
			var body struct{ Error struct{ Code string } }
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Code != "still_attached" {
				t.Fatalf("resume clients require a structured busy code: %s (%v)", w.Body, err)
			}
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

func TestResumeFinishedDeadlineAndEmptyCursorDoNotExtendDelivery(t *testing.T) {
	srv, _ := newTestServer(t, "")
	reg := srv.resumes
	defer reg.close()
	ctx, detach := context.WithCancel(t.Context())
	first := &resumeAttachment{Context: ctx, cancel: detach}
	grace := time.Minute
	run, _ := reg.create(reg.ownerMAC("fixture"), reg.runMAC("fixture"), "req_receipt", func() {}, grace, first)
	run.isSSE, run.headersSet = true, true
	run.startedAt = time.Now().Add(-time.Second)
	if !run.recordWrite(reg, []byte("data: [DONE]\n\n")) {
		t.Fatal("failed to journal the terminal event")
	}
	run.detach(reg, first)
	deadline := run.expiresAt
	run.finish(reg, grace)
	if deadline.IsZero() || !run.expiresAt.Equal(deadline) {
		t.Fatalf("completion extended original expiry: %v -> %v", deadline, run.expiresAt)
	}
	srv.History.Finish(history.Record{
		RequestID: run.requestID, StartedAt: float64(time.Now().Unix()), Result: "success", DeliveryState: "awaiting_delivery",
	})
	for _, cursor := range []int{1, 0} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/v1/request-resume", nil)
		srv.serveResume(w, r, run, cursor, false)
		record, _ := srv.History.Get(run.requestID)
		if cursor == 1 && (w.Body.Len() != 0 || record.DeliveryState != "awaiting_delivery" || record.FirstByteMs != nil) {
			t.Fatalf("empty cursor falsely marked delivery: %q %+v", w.Body, record)
		}
		if cursor == 0 && (w.Body.String() != "data: [DONE]\n\n" || record.DeliveryState != "delivered" || record.FirstByteMs == nil || *record.FirstByteMs < 900) {
			t.Fatalf("terminal frame not delivered: %q %+v", w.Body, record)
		}
		if !run.expiresAt.Equal(deadline) {
			t.Fatalf("attachment changed the finished deadline: %v", run.expiresAt)
		}
	}
}

func TestAttachedResumeWriterNeedsTerminalDataForDelivery(t *testing.T) {
	reg := newResumeRegistry()
	defer reg.close()
	ctx, cancel := context.WithCancel(t.Context())
	attachment := &resumeAttachment{Context: ctx, cancel: cancel}
	run, _ := reg.create(reg.ownerMAC("fixture"), reg.runMAC("fixture"), "req_fixture", func() {}, defaultGrace, attachment)
	run.protocol = "gemini"
	run.startedAt = time.Now()
	writer := &resumeWriter{ResponseWriter: httptest.NewRecorder(), reg: reg, run: run, attachment: attachment}
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.WriteHeader(http.StatusOK)
	if state := writer.deliveryState(); state == "delivered" {
		t.Fatalf("headers alone marked delivery: %s", state)
	}
	_, _ = writer.Write([]byte("\n\n"))
	_, _ = writer.Write([]byte(`data: {"candidates":[{"content":{"parts":[{"text":"prefix"}]}}]}` + "\n\n"))
	if state := writer.deliveryState(); state == "delivered" || run.firstByte == nil {
		t.Fatalf("a prefix was treated as a complete stream: %s, first byte=%v", state, run.firstByte)
	}
	_, _ = writer.Write([]byte(`data: {"candidates":[{"finishReason":"STOP"}]}` + "\n\n"))
	writer.Flush()
	if state := writer.deliveryState(); state != "delivered" {
		t.Fatalf("missing delivery after terminal frame: %s", state)
	}
}

func TestResumeWriteStopsBeforeChildCancellation(t *testing.T) {
	// Model the interval after net/http signals a disconnect but before
	// the derived attachment context has been canceled.
	clientDone := make(chan struct{})
	attachment := &resumeAttachment{Context: t.Context(), clientDone: clientDone}
	writes := 0
	send := func() error { writes++; return nil }
	if err := attachment.write(time.Time{}, send); err != nil {
		t.Fatal(err)
	}
	close(clientDone)
	if err := attachment.write(time.Time{}, send); !errors.Is(err, context.Canceled) {
		t.Fatalf("write after disconnect: %v", err)
	}
	if err := attachment.flush(time.Time{}, send); !errors.Is(err, context.Canceled) {
		t.Fatalf("flush after disconnect: %v", err)
	}
	if writes != 1 {
		t.Fatalf("started %d writes, want only the one before disconnect", writes)
	}
}

type stalledResumeWriter struct {
	*httptest.ResponseRecorder
	started chan struct{}
	release chan struct{}
}

func (w *stalledResumeWriter) Write([]byte) (int, error) {
	close(w.started)
	<-w.release
	return 0, context.DeadlineExceeded
}

func (w *stalledResumeWriter) SetWriteDeadline(deadline time.Time) error {
	if deadline.Before(time.Now()) {
		select {
		case <-w.release:
		default:
			close(w.release)
		}
	}
	return nil
}

func TestResumeTakeoverInterruptsStalledOriginalWrite(t *testing.T) {
	srv, _ := newTestServer(t, "")
	t.Cleanup(srv.StartShutdown)
	const key = "31000000-0000-4000-8000-000000000005"
	post := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	post.Header.Set("X-AIStudio-Run-Key", key)
	post.Header.Set("Authorization", "Bearer sk-test-key")
	old := &stalledResumeWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	producer, ctx, status := srv.beginResumeRun(old, post, post.Context(), "req_stalled", time.Now())
	if status != 0 {
		t.Fatalf("start failed: %d", status)
	}
	producer.Header().Set("X-Request-ID", "req_stalled")
	producer.Header().Set("Content-Type", "text/event-stream")
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		_, _ = producer.Write([]byte("data: prefix\n\n"))
	}()
	<-old.started

	get := httptest.NewRequest(http.MethodGet, "/v1/request-resume?replace=1", nil)
	get.Header = post.Header.Clone()
	resumed := &flushNotice{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(resumed, get)
	}()
	select {
	case <-oldDone:
	case <-time.After(time.Second):
		t.Fatal("replaced write did not receive an immediate deadline")
	}
	if ctx.Err() != nil {
		t.Fatalf("takeover cancelled generation: %v", ctx.Err())
	}
	_, _ = producer.Write([]byte("data: [DONE]\n\n"))
	_ = producer.FlushError()
	srv.endResumeRun(producer)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("replay did not finish")
	}
	if resumed.Body.String() != "data: prefix\n\ndata: [DONE]\n\n" || !slices.Equal(resumed.Header().Values("X-Request-ID"), []string{"req_stalled"}) {
		t.Fatalf("replay changed response or request identity: %q %+v", resumed.Body.String(), resumed.Header())
	}
}

func TestResumeReceiptPersistsPhysicalDeliveryAndExpiry(t *testing.T) {
	srv, _ := newTestServer(t, "dashboard")
	t.Cleanup(srv.StartShutdown)
	srv.Settings.MaxConcurrentRequests = 1
	for _, tt := range []struct {
		name, runKey, wantState, wantResult string
		wantStatus                          int
	}{
		{"replay", "31000000-0000-4000-8000-000000000006", "delivered", "success", http.StatusOK},
		{"expiry", "31000000-0000-4000-8000-000000000007", "expired", "cancelled", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			readTotals := func() (int, int) {
				t.Helper()
				w := historyV2Request(srv.Handler(), "/api/requests/stats", "dashboard")
				var stats struct {
					Totals struct{ Requests, Success int }
				}
				if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil || w.Code != http.StatusOK {
					t.Fatalf("stats: %d, %v", w.Code, err)
				}
				return stats.Totals.Requests, stats.Totals.Success
			}
			before, successes := readTotals()
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			app := srv.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(started)
				<-release
				srv.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			post := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
			post.Header.Set("X-AIStudio-Run-Key", tt.runKey)
			post.Header.Set("Authorization", "Bearer sk-test-key")
			w := httptest.NewRecorder()
			go func() {
				defer close(done)
				app.ServeHTTP(w, post)
			}()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
				<-done
			}()
			<-started
			duplicate := httptest.NewRecorder()
			srv.Handler().ServeHTTP(duplicate, post.Clone(t.Context()))
			if duplicate.Code != http.StatusConflict || !strings.Contains(duplicate.Body.String(), `"use_attach"`) {
				t.Fatalf("full producer pool hid the duplicate run: %d %s", duplicate.Code, duplicate.Body)
			}
			id := w.Header().Get("X-Request-ID")
			cancel()
			close(release)
			<-done
			rec, ok := srv.History.Get(id)
			if !ok || rec.StatusCode != 0 || rec.FirstByteMs != nil || rec.DeliveryState != "awaiting_delivery" || rec.ProducerResult != "success" {
				t.Fatalf("detached generation reported bytes that were never sent: %+v", rec)
			}
			if len(rec.Events) == 0 || !strings.Contains(rec.Events[len(rec.Events)-1].Message, "HTTP 未发送") {
				t.Fatalf("timeline hid the detached result: %+v", rec.Events)
			}
			if n, ok := readTotals(); n != before || ok != successes {
				t.Errorf("pending receipt changed counts: %d/%d -> %d/%d", successes, before, ok, n)
			}
			if tt.wantStatus != 0 {
				get := httptest.NewRequest(http.MethodGet, "/v1/request-resume", nil)
				get.Header = post.Header.Clone()
				replay := httptest.NewRecorder()
				srv.Handler().ServeHTTP(replay, get)
				if replay.Code != http.StatusOK || strings.TrimSpace(replay.Body.String()) != `{"ok":true}` ||
					!slices.Equal(replay.Header().Values("X-Request-ID"), []string{id}) {
					t.Fatalf("unexpected replay: %d %q %+v", replay.Code, replay.Body, replay.Header())
				}
			} else {
				reg := srv.resumes
				run, _, _ := reg.lookup(reg.ownerMAC("sk-test-key"), reg.runMAC(tt.runKey))
				if run == nil {
					t.Fatal("missing finished run before expiry")
				}
				run.mu.Lock()
				run.expireAtLocked(reg, time.Now())
				run.mu.Unlock()
			}
			deadline := time.Now().Add(time.Second)
			for {
				rec, _ = srv.History.Get(id)
				if rec.DeliveryState == tt.wantState || time.Now().After(deadline) {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if rec.DeliveryState != tt.wantState || rec.Result != tt.wantResult || rec.ProducerResult != "success" ||
				rec.StatusCode != tt.wantStatus || (rec.FirstByteMs != nil) != (tt.wantStatus != 0) {
				t.Fatalf("incorrect persisted receipt: %+v", rec)
			}
			// The expiry worker can commit the row just before it invalidates
			// the cached dashboard. Check the counts after the worker returns.
			srv.resumes.receipts.Wait()
			if tt.wantResult == "success" {
				successes++
			}
			if n, ok := readTotals(); n != before+1 || ok != successes {
				t.Errorf("final receipt: %d/%d, want %d/%d", ok, n, successes, before+1)
			}
		})
	}
}

func TestUnaryResumeKeepsConnectionAliveBeforeCompletion(t *testing.T) {
	srv, _ := newTestServer(t, "")
	t.Cleanup(srv.StartShutdown)
	srv.Settings.NonstreamKeepalive = true
	srv.Settings.StreamHeartbeatInterval = .005
	const runKey = "31000000-0000-4000-8000-000000000008"
	post := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	post.Header.Set("X-AIStudio-Run-Key", runKey)
	post.Header.Set("Authorization", "Bearer sk-test-key")
	producer, _, status := srv.beginResumeRun(httptest.NewRecorder(), post, post.Context(), "req_unary", time.Now())
	if status != 0 {
		t.Fatalf("start failed: %d", status)
	}
	producer.Header().Set("Content-Type", "application/json")
	producer.WriteHeader(http.StatusOK)
	get := httptest.NewRequest(http.MethodGet, "/v1/request-resume?replace=1", nil)
	get.Header = post.Header.Clone()
	resumed := &flushNotice{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(resumed, get)
	}()
	select {
	case <-resumed.flushed:
	case <-time.After(time.Second):
		t.Fatal("resumed connection waited silently for the producer")
	}
	_, _ = producer.Write([]byte(`{"ok":true}`))
	srv.endResumeRun(producer)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("resumed response did not finish")
	}
	if resumed.Code != http.StatusOK || !strings.HasPrefix(resumed.Body.String(), "\n") || strings.TrimSpace(resumed.Body.String()) != `{"ok":true}` {
		t.Fatalf("unexpected keepalive body: %d %q", resumed.Code, resumed.Body.String())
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
	original, _, status := srv.beginResumeRun(httptest.NewRecorder(), post, post.Context(), "req_claude_resume", time.Now())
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
	flushed := make(chan error, 1)
	handler := srv.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: partial\n\n"))
		flushed <- http.NewResponseController(w).Flush()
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
	// The underlying writer notifies start before the resumable writer
	// has recorded the successful flush. Cancel only after it returns.
	select {
	case err := <-flushed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("producer flush did not finish")
	}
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

// Simulate a socket that accepts a buffered JSON write but fails when the
// server tries to flush it. Earlier whitespace keepalives may have succeeded.
type failedJSONFlush struct {
	*httptest.ResponseRecorder
	heartbeat chan struct{}
}

func (w failedJSONFlush) FlushError() error {
	if strings.TrimSpace(w.Body.String()) != "" {
		return io.ErrClosedPipe
	}
	select {
	case w.heartbeat <- struct{}{}:
	default:
	}
	return nil
}

func TestResumeUnaryRequiresFinalFlush(t *testing.T) {
	const key = "31000000-0000-4000-8000-000000000026"
	for _, mode := range []string{"immediate", "after heartbeat"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := newTestServer(t, "")
			defer s.StartShutdown()
			s.Settings.NonstreamKeepalive = mode == "after heartbeat"
			s.Settings.StreamHeartbeatInterval = .005
			w := failedJSONFlush{httptest.NewRecorder(), make(chan struct{}, 1)}
			handler := s.middleware(http.HandlerFunc(func(wr http.ResponseWriter, r *http.Request) {
				s.serveUnary(wr, r, func(ctx context.Context) (map[string]any, error) {
					if s.Settings.NonstreamKeepalive {
						select {
						case <-w.heartbeat:
						case <-time.After(time.Second):
							return nil, context.DeadlineExceeded
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return map[string]any{"ok": true}, nil
				}, func(m map[string]any) any { return m })
			}))
			post := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
			post.Header.Set("Authorization", "Bearer sk-test-key")
			post.Header.Set("X-AIStudio-Run-Key", key)
			handler.ServeHTTP(w, post)

			id := w.Header().Get("X-Request-ID")
			row, ok := s.History.Get(id)
			if !ok || row.ProducerResult != "success" || row.DeliveryState != "awaiting_delivery" {
				t.Errorf("after failed flush: producer=%q delivery=%q", row.ProducerResult, row.DeliveryState)
			}
			reg := s.resumes
			run, _, _ := reg.lookup(reg.ownerMAC("sk-test-key"), reg.runMAC(key))
			if run == nil {
				t.Fatal("lost replay")
			}
			run.mu.Lock()
			holdsProducer := run.cancel != nil || run.tracker != nil || run.attachment != nil
			run.mu.Unlock()
			if holdsProducer {
				t.Error("sealed journal retains producer context or original connection")
			}

			get := httptest.NewRequest(http.MethodGet, "/v1/request-resume", nil)
			get.Header = post.Header.Clone()
			replay := httptest.NewRecorder()
			s.Handler().ServeHTTP(replay, get)
			row, _ = s.History.Get(id)
			if replay.Code != 200 || strings.TrimSpace(replay.Body.String()) != `{"ok":true}` || row.DeliveryState != "delivered" {
				t.Fatalf("replay: HTTP %d %q delivery=%q", replay.Code, replay.Body.String(), row.DeliveryState)
			}
		})
	}
}

// create registers a live run; returns (nil, true) when an active run with the
// same (owner, key) already exists, or (nil, false) when budgets are exhausted.
func (reg *resumeRegistry) create(owner, key resumeIdentity, requestID string, cancel context.CancelFunc, grace time.Duration, original *resumeAttachment) (*resumeRun, bool) {
	return reg.createRun(owner, key, requestID, cancel, grace, original, true)
}

// recordWrite feeds response bytes into the run's journal (SSE record split).
// Lock ordering is always reg.mu -> r.mu.
func (r *resumeRun) recordWrite(reg *resumeRegistry, data []byte) bool {
	return r.recordFrame(reg, data, unknownSSEFrame)
}

func (w *resumeWriter) deliveryState() string {
	w.run.mu.Lock()
	defer w.run.mu.Unlock()
	return w.run.receiptLocked().state
}
