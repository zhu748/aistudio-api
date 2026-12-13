package streaming

import (
	"encoding/json"
	"strings"
	"testing"

	"aistudioapi/internal/wire"
)

func TestCloseJSONFragmentBackslashAndUnclosedString(t *testing.T) {
	// Even number of trailing backslashes inside a string: must keep them!
	got := closeJSONFragment(`{"a":"path\\`)
	if got != `{"a":"path\\"}` {
		t.Fatalf("unexpected close for even backslashes: %q", got)
	}
	// Odd number of trailing backslashes: strip the dangling escape only.
	got = closeJSONFragment(`{"a":"path\`)
	if got != `{"a":"path"}` {
		t.Fatalf("unexpected close for odd backslash: %q", got)
	}
	// Unclosed string ending with comma must NOT have the comma stripped!
	got = closeJSONFragment(`{"a":"hello,`)
	if got != `{"a":"hello,"}` {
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
			p := New(1024)
			var rows []any
			var err error
			for _, piece := range []string{input[:split], input[split:]} {
				buf := []byte(piece)
				got, e := p.Feed(buf)
				clear(buf) // The caller can reuse its read buffer immediately.
				rows = append(rows, got...)
				if e != nil {
					err = e
					break
				}
			}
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
