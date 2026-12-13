package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestClaudeSingleToolHTTP(t *testing.T) {
	f := newToolCallFixture(t)
	const (
		auto    = `{"type":"auto","disable_parallel_tool_use":true}`
		anyTool = `{"type":"any","disable_parallel_tool_use":true}`
		named   = `{"type":"tool","name":"lookup","disable_parallel_tool_use":true}`
	)
	for _, tc := range []struct {
		name, choice  string
		reply         []byte
		status, calls int
		finish        string
	}{
		{"default", `{"type":"auto"}`, f.split, 200, 2, "tool_use"},
		{"enabled", `{"type":"auto","disable_parallel_tool_use":false}`, f.split, 200, 2, "tool_use"},
		{"none", `{"type":"none"}`, f.zero, 200, 0, "end_turn"},
		{"malformed", `{"type":"auto","disable_parallel_tool_use":"true"}`, f.one, 400, 0, ""},
		{"incompatible", `{"type":"none","disable_parallel_tool_use":true}`, f.zero, 400, 0, ""},
		{"zero", auto, f.zero, 200, 0, "end_turn"},
		{"one", auto, f.one, 200, 1, "tool_use"},
		{"split", auto, f.split, 502, 0, ""},
		{"same-frame", auto, f.together, 502, 0, ""},
		{"any", anyTool, f.one, 200, 1, "tool_use"},
		{"any-zero", anyTool, f.zero, 502, 0, ""},
		{"any-multi", anyTool, f.split, 502, 0, ""},
		{"named", named, f.one, 200, 1, "tool_use"},
		{"wrong-name", `{"type":"tool","name":"other","disable_parallel_tool_use":true}`, f.one, 502, 0, ""},
		{"truncated", named, f.truncated, 200, 0, "max_tokens"},
		{"draft-stop", named, f.draftStop, 200, 0, "max_tokens"},
		{"stopped", named, f.stopped, 200, 1, "tool_use"},
		{"late", auto, f.split, 502, 0, ""},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				target := f.normal
				fixture := &toolCallReply{data: tc.reply}
				var gate chan struct{}
				if tc.name == "late" {
					target = f.late
					gate = make(chan struct{})
					fixture.wait = gate
				}
				f.reply.Store(fixture)
				body := fmt.Sprintf(`{"model":"gemini-3.8-flash","max_tokens":128,"messages":[{"role":"user","content":"Check selected records."}],"tools":[{"name":"lookup","input_schema":{"type":"object"}},{"name":"other","input_schema":{"type":"object"}}],"stop_sequences":["<END>"],"stream":%t,"tool_choice":%s}`, stream, tc.choice)
				req, err := http.NewRequestWithContext(t.Context(), "POST", target.URL+"/v1/messages", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer sk-test-key")
				req.Header.Set("Content-Type", "application/json")
				res, err := f.normal.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				r := bufio.NewReader(res.Body)
				if gate != nil {
					line, err := r.ReadString('\n')
					close(gate)
					if err != nil || (!stream && line != " \n") || (stream && line != "event: ping\n") {
						t.Fatalf("heartbeat %q (%v)", line, err)
					}
				}
				data, err := io.ReadAll(r)
				if err != nil {
					t.Fatal(err)
				}
				wantHTTP := tc.status
				if wantHTTP == 502 && (stream || gate != nil) {
					wantHTTP = 200
				}
				sse := stream && wantHTTP == 200
				if res.StatusCode != wantHTTP || sse != strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
					t.Fatalf("HTTP %d wanted %d", res.StatusCode, wantHTTP)
				}
				var calls, done, failures int
				var finish, visible string
				type block struct{ Type, ID, Text string }
				read := func(line string) {
					t.Helper()
					var ev struct {
						Type    string
						Error   struct{ Type, Message string }
						Content []block
						Block   block  `json:"content_block"`
						Finish  string `json:"stop_reason"`
						Delta   struct {
							Text   string
							Finish string `json:"stop_reason"`
						}
					}
					if err := json.Unmarshal([]byte(line), &ev); err != nil {
						t.Fatal(err)
					}
					switch ev.Type {
					case "message":
						finish = ev.Finish
						done++
					case "message_delta":
						finish = ev.Delta.Finish
					case "message_stop":
						done++
					case "error":
						failures++
						if tc.status == 502 && (ev.Error.Type != "api_error" || !strings.Contains(ev.Error.Message, "disable_parallel_tool_use")) || tc.status == 400 && ev.Error.Type != "invalid_request_error" {
							t.Errorf("wrong error: %+v", ev.Error)
						}
					}
					for _, b := range append(ev.Content, ev.Block) {
						if b.Type == "tool_use" {
							calls++
							if calls == 1 && b.ID != "call-alpha" {
								t.Errorf("first tool ID: %q", b.ID)
							}
						}
						visible += b.Text
					}
					visible += ev.Delta.Text
				}
				if sse {
					for line := range strings.SplitSeq(string(data), "\n") {
						if payload, ok := strings.CutPrefix(line, "data: "); ok {
							read(payload)
						}
					}
				} else {
					read(string(data))
				}
				wantDone, wantVisible := 1, "Visible. "
				if tc.status != 200 {
					wantDone = 0
					if !sse {
						wantVisible = ""
					}
					if strings.Contains(string(data), "call-alpha") || strings.Contains(string(data), "input_json_delta") {
						t.Error("published rejected arguments")
					}
				}
				if tc.status == 502 {
					checkToolFailureReceipt(t, f.normal.Client(), target, res, "disable_parallel_tool_use")
				}
				if calls != tc.calls || done != wantDone || finish != tc.finish || failures != 1-wantDone || visible != wantVisible {
					t.Errorf("calls=%d done=%d finish=%q failures=%d text=%q", calls, done, finish, failures, visible)
				}
			})
		}
	}
}
