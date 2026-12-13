package streaming

import (
	"errors"
	"strings"
	"testing"
)

func TestWave3DParserDelimiterStackNestingLimitAndFinishRecovery(t *testing.T) {
	// 1. Mismatched closing delimiter must be rejected cleanly.
	pMismatch := New(1 << 20)
	if _, err := pMismatch.Feed([]byte(")]}'\n[[{\"k\":1]}")); err == nil {
		t.Fatal("expected error on mismatched closing delimiter")
	}

	// 2. Nesting deeper than 128 levels must fail with ErrNestingTooDeep.
	pDeep := New(1 << 20)
	deep := ")]}'\n" + strings.Repeat("[", maxNestingDepth+1)
	if _, err := pDeep.Feed([]byte(deep)); !errors.Is(err, ErrNestingTooDeep) {
		t.Fatalf("Feed(depth=%d) err = %v, want ErrNestingTooDeep", maxNestingDepth+1, err)
	}

	// 3. FinishRecovery extracts structured chunk + visible text and resets state idempotently.
	pRec := New(1 << 20)
	chunks, err := pRec.Feed([]byte(")]}'\n[[[[[[[[null,\"recovered chunk text"))
	if err != nil {
		t.Fatalf("Feed truncated chunk err = %v", err)
	}
	if len(chunks) != 0 {
		t.Fatalf("expected 0 closed chunks, got %d", len(chunks))
	}
	res := pRec.FinishRecovery()
	if res.Err != nil {
		t.Fatalf("FinishRecovery err = %v", res.Err)
	}
	if len(res.Parts) != 1 || res.Parts[0].Text != "recovered chunk text" {
		t.Fatalf("FinishRecovery Parts = %#v, want recovered chunk text", res.Parts)
	}
	if len(res.Chunk) == 0 {
		t.Fatalf("expected FinishRecovery Chunk populated, got nil")
	}
	if second := pRec.FinishRecovery(); second.Err != nil || len(second.Parts) != 0 || second.Chunk != nil {
		t.Fatalf("expected second FinishRecovery to be empty, got %+v", second)
	}

	// 4. closeJSONFragment keeps unmatched outer bracket if mismatched inner brace appears.
	closed := closeJSONFragment([]byte(`[{"a":[1}`))
	if !strings.HasSuffix(string(closed), "]") {
		t.Fatalf("closeJSONFragment should preserve unclosed outer array: %q", closed)
	}
}
