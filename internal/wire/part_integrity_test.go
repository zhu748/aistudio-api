package wire

import (
	"encoding/json"
	"testing"
)

func TestFunctionCallDoesNotSilentlyDiscardArgumentSuffix(t *testing.T) {
	call := func(args string) map[string]any {
		var row []any
		SetAt(&row, PartFunctionCall, []any{"lookup", args, "call-1"})
		return ParseResponsePart(row).FunctionCall
	}
	for _, args := range []string{`{"a":1} trailing`, `{"a":1}{"b":2}`} {
		got := call(args)
		if _, parsed := got["args"]; parsed || got["arguments"] != args || got["argument_text"] != args {
			t.Errorf("damaged arguments %q decoded as %#v", args, got)
		}
	}
	got := call("  {\"n\":9007199254740993} \n")
	m, _ := got["args"].(map[string]any)
	if m["n"] != json.Number("9007199254740993") || got["call_id"] != "call-1" {
		t.Errorf("valid arguments or call ID changed: %#v", got)
	}
}

func TestBufferedAudioKeepsCompressedBytesAndMediaType(t *testing.T) {
	const mime, b64 = "audio/ogg;rate=24000", "T2dnUw==" // Container marker only.
	var part, cand, chunk []any
	SetAt(&part, PartInlineData, []any{mime, b64})
	SetAt(&cand, CandContent, []any{[]any{part}, "model"})
	SetAt(&chunk, ChunkCandidates, []any{cand})
	out, err := ParseTextOutput(CompactJSON(chunk))
	if err != nil || len(out.Candidates) != 1 {
		t.Fatalf("response: %+v, %v", out, err)
	}
	c := out.Candidates[0]
	if len(c.Images) != 1 || c.Images[0].Mime != mime || c.Images[0].RawB64 != b64 ||
		len(c.OrderedParts) != 1 || c.OrderedParts[0].InlineData == nil ||
		*c.OrderedParts[0].InlineData != [2]string{mime, b64} {
		t.Fatalf("encoded audio was altered: %+v", c)
	}
}
