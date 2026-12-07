package streaming

import (
	"aistudioapi/internal/wire"
	"strings"
	"testing"
)

func TestClosedStreamRowPreservesLiteralLineBreaks(t *testing.T) {
	const row = "[[[[[[[[null,\"blue\npixel\"]],\"model\"],1]]]]]"
	for i := 1; i < len(row); i++ {
		p := New(1024)
		r, err := p.Feed([]byte(row[:i]))
		if err != nil {
			t.Fatalf("split %d: %v", i, err)
		}
		s, err := p.Feed([]byte(row[i:]))
		if err != nil || len(r)+len(s) != 1 {
			t.Fatalf("split %d: %v, rows %v %v", i, err, r, s)
		}
		var rows = append(r, s...)
		got := wire.ParseResponseChunk(rows[0].([]any))
		if got.Text != "blue\npixel" {
			t.Fatalf("text: %q", got.Text)
		}
	}
	p := New(1024)
	rows, err := p.Feed([]byte("[[[0],[1,broken]]]"))
	if err == nil || len(rows) != 1 {
		t.Fatalf("invalid row accepted/preceding row lost: %v, %v", rows, err)
	}
}

func TestEOFSurrogatesOnlyDropPossiblePairPrefixes(t *testing.T) {
	for _, tt := range []struct {
		tail string
		bad  bool
	}{
		{`\uD83D`, false}, {`\uD83D\`, false}, {`\uD83D\u`, false}, {`\uD83D\uD`, false}, {`\uD83D\uDE4`, false},
		{`\uD83D\u0`, true}, {`\uD83D\uD8`, true}, {`\uD83D\uA04`, true},
	} {
		p := New(1024)
		if _, err := p.Feed([]byte(`[[[[[[[[null,"visible` + tt.tail)); err != nil {
			t.Fatal(err)
		}
		res := p.FinishRecovery()
		if tt.bad {
			if res.Err == nil || !strings.Contains(res.Err.Error(), "surrogate") || len(res.Parts) != 0 {
				t.Errorf("%q: %#v", tt.tail, res)
			}
		} else if res.Err != nil || len(res.Parts) != 1 || res.Parts[0].Text != "visible" {
			t.Errorf("%q: %#v", tt.tail, res)
		}
	}
}
