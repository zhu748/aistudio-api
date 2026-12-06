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
