package wire

import (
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
