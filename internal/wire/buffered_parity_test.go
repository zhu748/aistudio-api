package wire

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestBufferedFramingNeverAcceptsDamagedPrefix(t *testing.T) {
	for _, tt := range []struct {
		raw  string
		want []any
	}{
		{"{} trailing", nil},
		{"{} []", nil}, {"{}\r[]", nil}, {"{}\u2028[]", nil},
		{"\u3000)]}'\x1c null \u2029", []any{nil}},
		{")]}'\n{bad}\n1\r\n{} trailing\n \u00a0[2]\u2028\n", []any{1, []any{2}}},
		{"{}\n{bad}\n[]", []any{map[string]any{}, []any{}}},
	} {
		got := ExtractOuterJSON(tt.raw)
		if len(got) != len(tt.want) || tt.want != nil && CompactJSON(got) != CompactJSON(tt.want) {
			t.Errorf("framing %q: got %s want %s", tt.raw, CompactJSON(got), CompactJSON(tt.want))
		}
	}
}

func TestBufferedOutputRejectsInvalidUTF8(t *testing.T) {
	// Direct wire callers see invalid UTF-8 first; the gateway gives an
	// unpaired surrogate precedence when both errors are present.
	for _, raw := range []string{"\"\xff\"", "\"\xff\\ud800\""} {
		if _, err := ParseTextOutput(raw); !errors.Is(err, ErrInvalidJSONUTF8) || !strings.Contains(err.Error(), "UTF-8") {
			t.Fatalf("invalid upstream text %q: %v", raw, err)
		}
	}
}

func TestSurrogateEscapesAfterPlainText(t *testing.T) {
	type namedString string
	type namedBytes []byte
	prefix := strings.Repeat("界", 1024)
	for _, tc := range []struct {
		suffix   string
		eof, bad bool
	}{
		{"", false, false},
		{`\\ud800`, false, false},
		{`\\\ud800`, false, true},
		{`\ud800\uDFFF`, false, false},
		{`\t\uDC00`, false, true},
		{`\ud800\uDC`, true, false},
		{`\ud800\uDC`, false, true},
		{`\ud800\uDB`, true, true},
		{`\ud7FF\uE000`, false, false},
		{`\uD8Af\udCaF\udBff\uDf00`, false, false},
		{`\udbff\uDc00\uDC00`, true, true},
		{`\udBff\uDg00`, true, true},
		{`\uDbff\uDF0x`, false, true},
		{`\uD800\uDCg`, true, true},
		{`\uD80\uDc00`, false, true}, // Re-scan inside a malformed escape.
		{`\ud800\\udc00`, true, true},
		{`\ud800\uDC00\ud800\udc0`, true, false},
		{`\ud800\uDC00\ud800\udc0`, false, true},
	} {
		raw := prefix + tc.suffix
		for _, err := range []error{
			ValidateJSONSurrogates(raw, tc.eof),
			ValidateJSONSurrogates([]byte(raw), tc.eof),
			ValidateJSONSurrogates(namedString(raw), tc.eof),
			ValidateJSONSurrogates(namedBytes(raw), tc.eof),
		} {
			if (err != nil) != tc.bad {
				t.Errorf("suffix=%q eof=%v: %v", tc.suffix, tc.eof, err)
			}
		}
	}
}

func TestBufferedPCMRuns(t *testing.T) {
	inline := func(mime, data, sig string) []any {
		var p []any
		SetAt(&p, PartInlineData, []any{mime, data})
		SetAt(&p, PartThoughtSignature, sig)
		return p
	}
	parts := []any{
		inline("audio/pcm", "AQI=", "first"), inline("audio/L16", "AwQ=", "last"), inline("audio/raw", "!", "bad"),
		inline("audio/wav", "BQY=", ""), inline("audio/pcm", "!", "empty"), inline("audio/pcm", "", ""),
	}
	var row, cand []any
	SetAt(&cand, CandContent, []any{parts, "model"})
	SetAt(&row, ChunkCandidates, []any{cand})
	out, err := ParseTextOutput(CompactJSON(row))
	if err != nil || len(out.Candidates) != 1 {
		t.Fatalf("parse: %v, %v", out, err)
	}
	ordered, images := out.Candidates[0].OrderedParts, out.Candidates[0].Images
	wav := base64.StdEncoding.EncodeToString(PCMToWAV([]byte{1, 2, 3, 4}))
	if len(ordered) != 3 || len(images) != 2 || ordered[0].InlineData == nil ||
		*ordered[0].InlineData != [2]string{"audio/wav", wav} || ordered[0].ThoughtSignature != "bad" ||
		images[0].RawB64 != wav || images[0].ThoughtSignature != "last" || images[1].RawB64 != "BQY=" ||
		ordered[2].ThoughtSignature != "empty" {
		t.Fatalf("ordered=%+v images=%+v", ordered, images)
	}
}

func TestBufferedPCMDoesNotMergeThoughtAndOutput(t *testing.T) {
	inline := func(data string, thought bool) []any {
		var p []any
		SetAt(&p, PartInlineData, []any{"audio/pcm", data})
		SetAt(&p, PartThoughtFlag, thought)
		return p
	}
	var row, cand []any
	SetAt(&cand, CandContent, []any{[]any{
		inline("AQI=", false), inline("AwQ=", true), inline("BQY=", true),
	}, "model"})
	SetAt(&row, ChunkCandidates, []any{cand})
	out, err := ParseTextOutput(CompactJSON(row))
	if err != nil || len(out.Candidates) != 1 {
		t.Fatalf("parse: %v, %v", out, err)
	}
	ordered := out.Candidates[0].OrderedParts
	visible := base64.StdEncoding.EncodeToString(PCMToWAV([]byte{1, 2}))
	thought := base64.StdEncoding.EncodeToString(PCMToWAV([]byte{3, 4, 5, 6}))
	if len(ordered) != 2 || ordered[0].Thought || !ordered[1].Thought ||
		ordered[0].InlineData == nil || ordered[0].InlineData[1] != visible ||
		ordered[1].InlineData == nil || ordered[1].InlineData[1] != thought {
		t.Fatalf("thought and visible data were merged: %+v", ordered)
	}
}
