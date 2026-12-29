package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/wire"
)

func TestStreamUsageEventsOwnTheirNestedMetadata(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	events := startMockStream(t, ctx, reader, nil, nil)
	if ev := receiveStreamEvent(t, ctx, events); ev.Type != "status" {
		t.Fatalf("first event = %+v", ev)
	}
	firstUsage := make([]any, wire.UsageReasoningTokens+1)
	firstUsage[wire.UsagePromptTokens] = 10
	firstUsage[wire.UsageVisibleTokens] = 4
	firstUsage[wire.UsageReasoningTokens] = 6
	firstUsage[wire.UsagePromptDetails] = []any{map[string]any{"kind": "original"}}
	first := make([]any, wire.ChunkUsage+1)
	first[wire.ChunkUsage] = firstUsage
	writeStreamRow(t, writer, "[[", first, "")
	ev := receiveStreamEvent(t, ctx, events)
	if ev.Type != "usage" {
		t.Fatalf("first meter event = %+v", ev)
	}
	// A consumer owns each emitted snapshot. Its annotations cannot become
	// counters or prompt details inherited by the next upstream snapshot.
	ev.Usage["prompt_tokens"] = 999
	ev.Usage["completion_tokens_details"].(map[string]any)["reasoning_tokens"] = 321
	ev.Usage["prompt_tokens_details"].([]any)[0].(map[string]any)["kind"] = "consumer"
	secondUsage := make([]any, wire.UsageVisibleTokens+1)
	secondUsage[wire.UsageVisibleTokens] = 5
	second := make([]any, wire.ChunkUsage+1)
	candidate := make([]any, wire.CandFinishReason+1)
	candidate[wire.CandFinishReason] = wire.FinishStop
	second[wire.ChunkCandidates] = []any{candidate}
	second[wire.ChunkUsage] = secondUsage
	writeStreamRow(t, writer, ",", second, "]]")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	ev = receiveStreamEvent(t, ctx, events)
	if ev.Type != "usage" || ev.Usage["prompt_tokens"] != 10 ||
		ev.Usage["completion_tokens"] != 11 ||
		ev.Usage["prompt_tokens_details"].([]any)[0].(map[string]any)["kind"] != "original" {
		t.Fatalf("second meter snapshot contaminated by consumer: %+v", ev)
	}
	done := false
	for next := range events {
		if next.Err != nil {
			t.Fatal(next.Err)
		}
		done = done || next.Type == "done"
	}
	if !done {
		t.Fatal("complete stream omitted terminal event")
	}
}

// startMockStream runs the same pump as production, with a local response body.
func startMockStream(t *testing.T, ctx context.Context, body io.ReadCloser, settings *config.Settings, prepared *Prepared) <-chan Event {
	t.Helper()
	client := NewClient(nil, nil, nil, settings)
	t.Cleanup(client.Close)
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}
	events := make(chan Event)
	go client.pumpStream(ctx, resp, time.Now(), events, nil, nil, prepared, nil)
	return events
}

func writeStreamRow(t *testing.T, writer io.Writer, prefix string, row []any, suffix string) {
	t.Helper()
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(writer, "%s%s%s", prefix, data, suffix); err != nil {
		t.Fatal(err)
	}
}

func receiveStreamEvent(t *testing.T, ctx context.Context, events <-chan Event) Event {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("stream closed unexpectedly")
		}
		return ev
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return Event{}
	}
}

type blockedBody struct {
	started, closed chan struct{}
	once            sync.Once
	calls           atomic.Int32
}

func (body *blockedBody) Read([]byte) (int, error) {
	close(body.started)
	<-body.closed
	return 0, io.ErrClosedPipe
}

func (body *blockedBody) Close() error {
	body.calls.Add(1)
	body.once.Do(func() { close(body.closed) })
	return nil
}

func TestStreamInterruptionClosesBodyExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		readTimeout float64
		cancel      bool
	}{
		{"read timeout", .01, false},
		{"request cancelled while waiting for upstream bytes", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waitCtx, stopWaiting := context.WithTimeout(t.Context(), 3*time.Second)
			defer stopWaiting()
			ctx, cancel := context.WithCancel(waitCtx)
			defer cancel()
			body := &blockedBody{started: make(chan struct{}), closed: make(chan struct{})}
			defer body.once.Do(func() { close(body.closed) })
			events := startMockStream(t, ctx, body, &config.Settings{UpstreamReadTimeout: tc.readTimeout}, nil)
			if ev := receiveStreamEvent(t, waitCtx, events); ev.Type != "status" {
				t.Fatalf("first event = %+v", ev)
			}
			select {
			case <-body.started:
			case <-waitCtx.Done():
				t.Fatal("stream never entered its read")
			}
			if tc.cancel {
				cancel()
			} else if ev := receiveStreamEvent(t, waitCtx, events); ev.Type != "error" || ev.Err == nil {
				t.Fatalf("timeout event = %+v", ev)
			}
			for {
				select {
				case ev, ok := <-events:
					if !ok {
						if n := body.calls.Load(); n != 1 {
							t.Fatalf("body closed %d times, want exactly once", n)
						}
						return
					}
					// Cancelled streams may already have an error queued, but
					// neither interruption is a successful terminal response.
					if !tc.cancel || ev.Type != "error" {
						t.Fatalf("unexpected terminal event %+v", ev)
					}
				case <-waitCtx.Done():
					t.Fatal("interruption did not release the response body")
				}
			}
		})
	}
}
