package streaming

import (
	"encoding/json"
	"strings"
	"testing"

	"aistudioapi/internal/wire"
)

// Reuse each caller-owned buffer immediately after Feed, as real readers do.
func feedSplit(p *Parser, input string, split int) ([]any, error) {
	var rows []any
	for _, piece := range []string{input[:split], input[split:]} {
		buf := []byte(piece)
		got, err := p.Feed(buf)
		clear(buf)
		rows = append(rows, got...)
		if err != nil {
			return rows, err
		}
	}
	return rows, nil
}

func TestCloseJSONFragmentBackslashAndUnclosedString(t *testing.T) {
	// Even number of trailing backslashes inside a string: must keep them!
	got := closeJSONFragment([]byte(`{"a":"path\\`))
	if string(got) != `{"a":"path\\"}` {
		t.Fatalf("unexpected close for even backslashes: %q", got)
	}
	// Odd number of trailing backslashes: strip the dangling escape only.
	got = closeJSONFragment([]byte(`{"a":"path\`))
	if string(got) != `{"a":"path"}` {
		t.Fatalf("unexpected close for odd backslash: %q", got)
	}
	// Unclosed string ending with comma must NOT have the comma stripped!
	got = closeJSONFragment([]byte(`{"a":"hello,`))
	if string(got) != `{"a":"hello,"}` {
		t.Fatalf("unexpected close for string ending with comma: %q", got)
	}
}

func TestEOFRecoveryPublishesOnlyVisibleText(t *testing.T) {
	part := []any{nil, "keep this", nil}
	wire.SetAt(&part, wire.PartThoughtSignature, "fixture-signature")
	call := []any{}
	wire.SetAt(&call, wire.PartFunctionCall, []any{"lookup", map[string]any{"query": "missing-tail"}, "fixture-call"})
	row := []any{[]any{[]any{[]any{[]any{part, call}, "model"}, wire.FinishStop}}, nil, []any{123}}
	data, err := json.Marshal([]any{[]any{row}})
	if err != nil {
		t.Fatal(err)
	}
	cut := strings.Index(string(data), "missing-tail") + len("missing")
	p := New(1024)
	if rows, err := p.Feed(data[:cut]); err != nil || len(rows) != 0 {
		t.Fatalf("incomplete row emitted: %v, %v", rows, err)
	}
	parts, err := p.Finish()
	if err != nil || len(parts) != 1 || parts[0].Text != "keep this" ||
		parts[0].ThoughtSignature != "" || parts[0].FunctionCall != nil {
		t.Fatalf("unexpected recovered parts: %+v, %v", parts, err)
	}
}

func TestSplitPrefixAndPartialUnicodeEscape(t *testing.T) {
	p := New(1024)
	for _, chunk := range []string{" \n  )]", "}", "'\r\n", `[[[[[[[[null,"prefix 😀\uD83D\uD`} {
		rows, err := p.Feed([]byte(chunk))
		if err != nil || len(rows) != 0 {
			t.Fatalf("unexpected row for %q: %v, %v", chunk, rows, err)
		}
	}
	parts, err := p.Finish()
	if err != nil || len(parts) != 1 || parts[0].Text != "prefix 😀" {
		t.Fatalf("recovered text: %+v, %v", parts, err)
	}
}

func TestParserAdvancesPastGarbageAndEnforcesMaxChunk(t *testing.T) {
	p := New(1024)
	// Invalid leading token followed by a valid array.
	if _, err := p.Feed([]byte(`???[[[[["ok"]]]]`)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	p2 := New(16)
	if _, err := p2.Feed([]byte(strings.Repeat("x", 32))); err == nil {
		t.Fatalf("expected maxChunk overflow error")
	}
}

func TestFeedSurrogateBoundaries(t *testing.T) {
	const prefix = `[[["plain"],["escaped \\uD800 and paired \uD83D\uDE42",9007199254740993],`
	for _, tc := range []struct {
		row, problem string
	}{
		{`["last"]`, ""},
		{`["bad \uD800"]`, "surrogate"},
		{`["bad \\\uDC00"]`, "surrogate"},
		{`[{"\uD800\uD800":1}]`, "surrogate"},
		{"[\"\xff\\uD800\"]", "UTF-8"},
	} {
		input := prefix + tc.row + "]]"
		for split := 0; split <= len(input); split++ {
			rows, err := feedSplit(New(1024), input, split)
			if tc.problem == "" {
				if err != nil || len(rows) != 3 || rows[2].([]any)[0] != "last" {
					t.Fatalf("split %d: %v, %v", split, rows, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.problem) || len(rows) != 2 {
				t.Fatalf("row %q split %d: %v, %v", tc.row, split, rows, err)
			}
			paired := rows[1].([]any)
			if rows[0].([]any)[0] != "plain" || paired[0] != `escaped \uD800 and paired 🙂` || paired[1] != json.Number("9007199254740993") {
				t.Fatalf("split %d: preceding rows changed: %v", split, rows)
			}
		}
	}
}

func TestEOFRecoveryPreservesPrefixAndParserLimit(t *testing.T) {
	// The first repair expands controls, but fails on a damaged second
	// part. Cutting at the preceding comma must still see the original.
	const text = "prefix\x00\t\r\n\b\f\x1f"
	const row = `[[[[[[null,"` + text + `"],broken`
	p := New(len(row))
	input := []byte("[[" + row)
	if got, err := p.Feed(input); err != nil || len(got) != 0 {
		t.Fatalf("partial row: %v, %v", got, err)
	}
	clear(input)
	recovered := p.FinishRecovery()
	if recovered.Err != nil || len(recovered.Parts) != 1 || p.BufferedBytes() != 0 {
		t.Fatalf("unexpected recovery: %+v, buffered %d", recovered, p.BufferedBytes())
	}
	if _, err := p.Feed([]byte("[[" + row + "x")); err != ErrChunkTooLarge {
		t.Fatalf("after reset: got %v, want size limit", err)
	}
	if got := recovered.Parts[0].Text; got != text {
		t.Fatalf("recovered prefix changed: got %q, want %q", got, text)
	}
}

func TestClosedControlRepairKeepsNumberAndNextRow(t *testing.T) {
	const data = "[[[\"a\x01\n\x1fb\",9007199254740993],[\"x\"]]]"
	p := New(len(data))
	rows, err := p.Feed([]byte(data))
	if err != nil || len(rows) != 2 {
		t.Fatalf("closed rows: %v, %v", rows, err)
	}
	first := rows[0].([]any)
	if first[0] != "a\x01\n\x1fb" || first[1] != json.Number("9007199254740993") ||
		rows[1].([]any)[0] != "x" {
		t.Fatalf("changed content or number precision: %v", rows)
	}
}

func TestEOFRecoveryCutOrder(t *testing.T) {
	const first = `[[[[[[null,"a\",[,]"]`
	const row = first + `]]]]`
	for _, tc := range []struct{ fragment, want string }{
		{first + `,[null,"later"]]]]],broken`, row + "]"}, // depth 5 before 1
		{first + `]],1]],broken`, row + "]"},              // depth 3 before 1
		{row + `,9007199254740993,broken`, row + ",9007199254740993]"},
		{first[:len(first)-1] + ",broken", row + "]"},    // other depth
		{first[:len(first)-1] + ",0]bad,broken", "null"}, // no older fallback
	} {
		p := New(1024)
		if rows, err := p.Feed([]byte("[[" + tc.fragment)); err != nil || len(rows) != 0 {
			t.Fatalf("%s: %v, %v", tc.fragment, rows, err)
		}
		got := p.FinishRecovery()
		if b, err := json.Marshal(got.Chunk); got.Err != nil || err != nil || string(b) != tc.want {
			t.Fatalf("%s: got %s, %v, %v; want %s", tc.fragment, b, got.Err, err, tc.want)
		}
	}
}

func TestFeedChunkSizeAcrossReads(t *testing.T) {
	const first = `[[[1],`
	for _, tc := range []struct {
		data     string
		wantRows int
		wantErr  error
	}{
		{first + `["abcd"]]]`, 2, nil}, // closing bracket is byte eight
		{first + `["abcdef`, 1, nil},
		{first + `["abcde"]]]`, 1, ErrChunkTooLarge},
		{first + `["abcdefg`, 1, ErrChunkTooLarge},
		{first + `["abcde"}`, 1, ErrChunkTooLarge}, // size error before delimiter error
		// Inter-row framing has the same independent limit.
		{"[[" + strings.Repeat(" ", 6) + "[1]]]", 1, nil},
		{"[[" + strings.Repeat(" ", 7) + "[1]]]", 0, ErrChunkTooLarge},
		{first + strings.Repeat(" ", 7) + "[2]]]", 2, nil},
		{first + strings.Repeat(" ", 8) + "[2]]]", 1, ErrChunkTooLarge},
	} {
		for split := 0; split <= len(tc.data); split++ {
			rows, err := feedSplit(New(8), tc.data, split)
			if err != tc.wantErr || len(rows) != tc.wantRows ||
				(len(rows) != 0 && rows[0].([]any)[0] != json.Number("1")) {
				t.Fatalf("split %d of %q: got %v, %v; want %d rows, %v", split, tc.data, rows, err, tc.wantRows, tc.wantErr)
			}
		}
	}
}

func TestStringSpanRespectsChunkBudgetAtEverySplit(t *testing.T) {
	for _, row := range []string{`["ab\\\\cd"]`, `["ab\"cd"]`, `["\uD83D\uDE42"]`, `["中文"]`} {
		for split := 0; split <= len(row)+4; split++ {
			input := "[[" + row + "]]"
			rows, err := feedSplit(New(len(row)), input, split)
			if err != nil || len(rows) != 1 {
				t.Fatalf("%q split %d: exact budget rejected (%v, %v)", row, split, rows, err)
			}
			rows, err = feedSplit(New(len(row)-1), input, split)
			if err != ErrChunkTooLarge || len(rows) != 0 {
				t.Fatalf("%q split %d: oversized accepted (%v, %v)", row, split, rows, err)
			}
		}
	}
}
