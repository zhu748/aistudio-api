package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/history"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

type toolCallReply struct {
	data      []byte
	wait      <-chan struct{}
	shortBody bool
}

type toolCallFixture struct {
	normal, late                                    *httptest.Server
	reply                                           atomic.Pointer[toolCallReply]
	zero, one, split, together, truncated, stopped  []byte
	draftStop, emptyThoughtStop, visibleThoughtStop []byte
}

func newToolCallFixture(t *testing.T) *toolCallFixture {
	t.Helper()
	f := new(toolCallFixture)
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"proof":"fixture"}`)
	}))
	t.Cleanup(signer.Close)
	newLocalGateway := func(heartbeat bool) *httptest.Server {
		t.Helper()
		srv, _ := newTestServer(t, "")
		if err := srv.Store.Create(accounts.Meta{ID: "fixture", Enabled: true}, map[string]string{"SAPISID": "fixture-cookie"}); err != nil {
			t.Fatal(err)
		}
		srv.Client.Signer = waa.NewSigner(signer.URL, "")
		if heartbeat {
			srv.Settings.NonstreamKeepalive = true
			srv.Settings.StreamHeartbeatInterval = 0.015
		}
		return httptest.NewServer(srv.Handler())
	}

	row := func(finish int, parts ...*wire.Part) json.RawMessage {
		t.Helper()
		candidate := make([]any, wire.CandFinishReason+1)
		candidate[wire.CandContent] = (&wire.Content{Role: "model", Parts: parts}).ToWire()
		candidate[wire.CandFinishReason] = finish
		row := make([]any, wire.ChunkResponseID+1)
		row[wire.ChunkCandidates] = []any{candidate}
		if finish != wire.FinishContinuing {
			row[wire.ChunkUsage] = []any{8, 3, 11}
			row[wire.ChunkResponseID] = "fixture-turn"
		}
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	text := func(text string) *wire.Part { return &wire.Part{Text: &text} }
	call := func(id string) *wire.Part {
		return &wire.Part{FunctionCall: []any{"lookup", map[string]any{"id": id}, id}}
	}
	first, second := call("call-alpha"), call("call-beta")
	reply := func(rows ...json.RawMessage) []byte {
		t.Helper()
		data, err := json.Marshal([]any{rows})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	prefix := row(wire.FinishContinuing, text("Visible. "))
	f.zero = reply(prefix, row(wire.FinishStop))
	f.one = reply(prefix, row(wire.FinishContinuing, first), row(wire.FinishStop))
	f.split = reply(prefix, row(wire.FinishContinuing, first), row(wire.FinishContinuing, second), row(wire.FinishStop))
	f.together = reply(prefix, row(wire.FinishStop, first, second))
	f.truncated = reply(prefix, row(wire.FinishContinuing, first, second), row(2))
	f.draftStop = reply(prefix, row(wire.FinishContinuing, text("<EN")),
		row(wire.FinishContinuing, first), row(2, text("D> discard me")))
	f.stopped = reply(prefix, row(wire.FinishContinuing, first), row(wire.FinishContinuing, text("<EN")),
		row(wire.FinishContinuing, text("D> discard me")), row(wire.FinishStop, second))
	thoughtBoundary := func(thought string) []byte {
		return reply(prefix, row(wire.FinishContinuing, first), row(wire.FinishContinuing, text("<EN")),
			row(wire.FinishContinuing, &wire.Part{Text: &thought, Thought: true}),
			row(wire.FinishStop, text("D> discard me"), second))
	}
	f.emptyThoughtStop, f.visibleThoughtStop = thoughtBoundary(""), thoughtBoundary("Consider records.")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture := f.reply.Load()
		if fixture.wait != nil {
			select {
			case <-fixture.wait:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if fixture.shortBody {
			w.Header().Set("Content-Length", strconv.Itoa(len(fixture.data)+25))
		}
		_, _ = w.Write(fixture.data)
	}))
	t.Cleanup(upstream.Close)
	original := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	t.Cleanup(func() { transport.GenerateContentURL = original })
	f.normal, f.late = newLocalGateway(false), newLocalGateway(true)
	t.Cleanup(f.normal.Close)
	t.Cleanup(f.late.Close)
	f.normal.Client().Timeout = 4 * time.Second
	return f
}

func TestChatParallelToolCallsHTTP(t *testing.T) {
	f := newToolCallFixture(t)
	httpServer, lateServer := f.normal, f.late
	client := httpServer.Client()
	for _, tc := range []struct {
		name, flags, finish   string
		textSuffix, reasoning string
		upstream              []byte
		calls                 int
		conflict, late        bool
	}{
		{name: "default", finish: "tool_calls", upstream: f.split, calls: 2},
		{name: "enabled", flags: `,"parallel_tool_calls":true`, finish: "tool_calls", upstream: f.split, calls: 2},
		{name: "zero", flags: `,"parallel_tool_calls":false`, finish: "stop", upstream: f.zero},
		{name: "one", flags: `,"parallel_tool_calls":false`, finish: "tool_calls", upstream: f.one, calls: 1},
		{name: "conflict-split", flags: `,"parallel_tool_calls":false`, upstream: f.split, conflict: true},
		{name: "conflict-same-frame", flags: `,"parallel_tool_calls":false`, upstream: f.together, conflict: true},
		{name: "conflict-late", flags: `,"parallel_tool_calls":false`, upstream: f.split, conflict: true, late: true},
		{name: "truncated", flags: `,"parallel_tool_calls":false`, finish: "length", upstream: f.truncated},
		{name: "draft-stop", flags: `,"parallel_tool_calls":false,"stop":["<END>"]`, finish: "length", upstream: f.draftStop},
		{name: "stopped", flags: `,"parallel_tool_calls":false,"stop":["<END>"]`, finish: "tool_calls", upstream: f.stopped, calls: 1},
		{name: "empty-thought-stop", flags: `,"stop":["<END>"]`, finish: "tool_calls", upstream: f.emptyThoughtStop, calls: 1},
		{name: "empty-thought-single-tool", flags: `,"parallel_tool_calls":false,"stop":["<END>"]`, finish: "tool_calls", upstream: f.emptyThoughtStop, calls: 1},
		{name: "visible-thought-boundary", flags: `,"stop":["<END>"]`, finish: "tool_calls", upstream: f.visibleThoughtStop, calls: 2, textSuffix: "<END> discard me", reasoning: "Consider records."},
	} {
		for _, stream := range []bool{false, true} {
			if tc.late && stream {
				continue
			}
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				fixture := &toolCallReply{data: tc.upstream}
				var heartbeat chan struct{}
				target := httpServer
				if tc.late {
					heartbeat = make(chan struct{})
					fixture.wait = heartbeat
					target = lateServer
				}
				f.reply.Store(fixture)
				body := fmt.Sprintf(`{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"Look up the selected records."}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"stream":%t%s}`, stream, tc.flags)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target.URL+"/v1/chat/completions", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer sk-test-key")
				req.Header.Set("Content-Type", "application/json")
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				reader := bufio.NewReader(res.Body)
				if heartbeat != nil {
					line, err := reader.ReadString('\n')
					close(heartbeat)
					if line != " \n" || err != nil {
						t.Fatalf("did not observe a committed JSON heartbeat: %q %v", line, err)
					}
				}
				payload, err := io.ReadAll(reader)
				if err != nil {
					t.Fatal(err)
				}
				wantHTTP, wantType := http.StatusOK, "application/json"
				if stream {
					wantType = "text/event-stream"
				} else if tc.conflict && !tc.late {
					wantHTTP = http.StatusBadGateway
				}
				if res.StatusCode != wantHTTP || !strings.HasPrefix(res.Header.Get("Content-Type"), wantType) {
					t.Fatalf("HTTP %d %v: %s", res.StatusCode, res.Header, payload)
				}

				type projection struct {
					Content   string
					Reasoning string                `json:"reasoning_content"`
					Calls     []struct{ ID string } `json:"tool_calls"`
				}
				var calls []string
				var visible, reasoning strings.Builder
				var finish string
				var errors, done int
				read := func(data string) {
					t.Helper()
					if data == "[DONE]" {
						done++
						return
					}
					var event struct {
						Choices []struct {
							Message, Delta projection
							Finish         string `json:"finish_reason"`
						}
						Error *struct {
							Code    int
							Message string
						}
					}
					if err := json.Unmarshal([]byte(data), &event); err != nil {
						t.Fatalf("decode %q: %v", data, err)
					}
					if event.Error != nil {
						errors++
						if event.Error.Code != 502 || !strings.Contains(event.Error.Message, "parallel_tool_calls=false") {
							t.Errorf("wrong failure: %+v", event.Error)
						}
					}
					for _, choice := range event.Choices {
						value := choice.Message
						if stream {
							value = choice.Delta
						}
						visible.WriteString(value.Content)
						reasoning.WriteString(value.Reasoning)
						for _, call := range value.Calls {
							calls = append(calls, call.ID)
						}
						if choice.Finish != "" {
							finish = choice.Finish
						}
					}
				}
				if stream {
					for line := range strings.SplitSeq(string(payload), "\n") {
						if data, ok := strings.CutPrefix(line, "data: "); ok {
							read(data)
						}
					}
				} else {
					read(string(payload))
				}
				wantErrors, wantDone, wantText := 0, 0, "Visible. "+tc.textSuffix
				if tc.conflict {
					wantErrors = 1
					if !stream {
						wantText = ""
					}
				} else if stream {
					wantDone = 1
				}
				expectedCalls := []string{"call-alpha", "call-beta"}[:tc.calls]
				if !slices.Equal(calls, expectedCalls) || finish != tc.finish || errors != wantErrors || done != wantDone || visible.String() != wantText || reasoning.String() != tc.reasoning {
					t.Fatalf("unexpected Chat projection: calls=%v, finish=%q, errors=%d, done=%d, text=%q, reasoning=%q:\n%s",
						calls, finish, errors, done, visible.String(), reasoning.String(), payload)
				}
				if tc.conflict {
					checkToolFailureReceipt(t, client, target, res, "parallel_tool_calls=false")
				}
			})
		}
	}
}

func checkToolFailureReceipt(t *testing.T, client *http.Client, target *httptest.Server, res *http.Response, flag string) {
	t.Helper()
	requestID := res.Header.Get("X-Request-ID")
	detail, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target.URL+"/api/requests/"+requestID, nil)
	if err != nil {
		t.Fatal(err)
	}
	detail.Header.Set("Authorization", "Bearer sk-test-key")
	record, err := client.Do(detail)
	if err != nil {
		t.Fatal(err)
	}
	defer record.Body.Close()
	var outcome history.Record
	if err := json.NewDecoder(record.Body).Decode(&outcome); err != nil {
		t.Fatal(err)
	}
	// Record the real HTTP status and the separate outcome.
	if record.StatusCode != http.StatusOK || outcome.Result != "error" || outcome.StatusCode != res.StatusCode ||
		!strings.Contains(outcome.Error, flag) {
		t.Fatalf("request history did not record the conflict: %d %+v", record.StatusCode, outcome)
	}
}
