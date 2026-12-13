package api

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"aistudioapi/internal/wire"
)

// The summary-part completion event differentiates an exhausted generation
// from a completed summary followed by unfinished answer text.
func TestResponsesReasoningSummaryPartStatusHTTP(t *testing.T) {
	f := newToolCallFixture(t)
	const reasoning = "考量 selected records"
	const answer = "Visible answer"
	candidateRow := func(finish int, parts ...*wire.Part) any {
		candidate := make([]any, wire.CandFinishReason+1)
		candidate[wire.CandContent] = (&wire.Content{Role: "model", Parts: parts}).ToWire()
		candidate[wire.CandFinishReason] = finish
		row := make([]any, wire.ChunkResponseID+1)
		row[wire.ChunkCandidates] = []any{candidate}
		if finish != wire.FinishContinuing {
			row[wire.ChunkResponseID] = "fixture-summary"
		}
		return row
	}
	text, thought := answer, reasoning
	prefix := candidateRow(wire.FinishContinuing, &wire.Part{Text: &thought, Thought: true})
	const maxTokens = 2
	for _, tc := range []struct {
		name, terminal, partStatus, itemStatus string
		finish                                 any
		aborted                                bool
	}{
		{"complete", "completed", "", "completed", candidateRow(wire.FinishStop), false},
		{"truncated-summary", "incomplete", "incomplete", "incomplete", candidateRow(maxTokens), false},
		{"truncated-answer", "incomplete", "", "completed", candidateRow(maxTokens, &wire.Part{Text: &text}), false},
		{"upstream-cut", "failed", "incomplete", "incomplete", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal([]any{[]any{prefix, tc.finish}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.aborted {
				// Deliver the first complete row, then stop inside the next one.
				body = []byte(strings.TrimSuffix(string(body), "null]]") + "[")
			}
			f.reply.Store(&toolCallReply{data: body, shortBody: tc.aborted})
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.normal.URL+"/v1/responses",
				strings.NewReader(`{"model":"gemini-3.8-flash","input":"Check the records.","stream":true}`))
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
			payload, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
				t.Fatalf("HTTP %d (%v): %s", res.StatusCode, err, payload)
			}
			type part struct{ Type, Text string }
			type item struct {
				Type, ID, Status string
				Summary          []part
			}
			var id, terminal string
			var sequence, added, ended, closed int
			for line := range strings.SplitSeq(string(payload), "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok {
					continue
				}
				var e struct {
					Type           string
					Status         json.RawMessage
					SequenceNumber int    `json:"sequence_number"`
					ItemID         string `json:"item_id"`
					Part           part
					Item           item
					Response       struct {
						Status string
						Output []item
					}
				}
				if err := json.Unmarshal([]byte(data), &e); err != nil {
					t.Fatal(err)
				}
				if e.SequenceNumber != sequence || terminal != "" {
					t.Fatalf("duplicate/out-of-order event %s (seq %d, want %d) after %q", e.Type, e.SequenceNumber, sequence, terminal)
				}
				sequence++
				switch e.Type {
				case "response.reasoning_summary_part.added":
					added++
					id = e.ItemID
				case "response.reasoning_summary_part.done":
					ended++
					if added != 1 || id == "" || e.ItemID != id || e.Part != (part{"summary_text", reasoning}) {
						t.Fatalf("reasoning completion did not match its part: %s", data)
					}
					wantStatus := ""
					if tc.partStatus != "" {
						wantStatus = strconv.Quote(tc.partStatus)
					}
					if string(e.Status) != wantStatus {
						t.Errorf("reasoning part completion status: want %q; got %s", tc.partStatus, data)
					}
				case "response.output_item.done":
					if e.Item.Type == "reasoning" {
						closed++
						if ended != 1 || e.Item.ID != id || e.Item.Status != tc.itemStatus || !slices.Equal(e.Item.Summary, []part{{"summary_text", reasoning}}) {
							t.Errorf("wrong reasoning completion: %s", data)
						}
					}
				case "response.completed", "response.incomplete", "response.failed":
					terminal = e.Response.Status
					if e.Type != "response."+tc.terminal || closed != 1 || len(e.Response.Output) == 0 || e.Response.Output[0].ID != id || e.Response.Output[0].Status != tc.itemStatus || !slices.Equal(e.Response.Output[0].Summary, []part{{"summary_text", reasoning}}) {
						t.Errorf("wrong terminal snapshot: %s", data)
					}
				}
			}
			if added != 1 || ended != 1 || closed != 1 || terminal != tc.terminal {
				t.Fatalf("expected balanced reasoning events and %s, got %d/%d/%d and %q:\n%s", tc.terminal, added, ended, closed, terminal, payload)
			}
		})
	}
}
