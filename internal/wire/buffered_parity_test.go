package wire

import (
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
	raw := string([]byte{'"', 0xff, '"'})
	if _, err := ParseTextOutput(raw); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("invalid upstream text accepted: %v", err)
	}
}
