package signatures

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
)

// Compare complete encodings, not parsed values: changing even one escape
// or the spelling of a number would invalidate stored history digests.
func TestCanonicalJSONAndHash(t *testing.T) {
	check := func(value any, want string) {
		t.Helper()
		if got := CanonicalJSON(value); got != want {
			t.Fatalf("canonical JSON: got %q, want %q", got, want)
		}
		sum := sha256.Sum256([]byte(want))
		if got := Hash(value); got != hex.EncodeToString(sum[:]) {
			t.Fatalf("hash: got %s, want %x", got, sum)
		}
	}
	// Typed nil containers intentionally differ from encoding/json.
	check([]any{[]any(nil), map[string]any(nil), nil}, "[[],{},null]")
	var reference strings.Builder
	enc := json.NewEncoder(&reference)
	enc.SetEscapeHTML(false)
	compare := func(value any) {
		t.Helper()
		reference.Reset()
		if err := enc.Encode(value); err != nil {
			t.Fatal(err)
		}
		check(value, strings.TrimSuffix(reference.String(), "\n"))
	}
	for i := range 256 {
		s := "<&>abc" + string([]byte{byte(i)})
		compare(map[string]any{s: s, "z": []any{true, false, nil}})
	}
	for _, n := range []int{0, 126, 127, 128, 129, 4096} {
		s := strings.Repeat("x", n)
		compare([]any{s, s + "\n", s + "\\", s + "\"", s + "\u2028\u2029", s + "文字🙂", s + "\xe2\x82"})
	}
	compare([]any{math.MinInt, math.MaxInt, int64(math.MinInt64), int64(math.MaxInt64), -1, 0,
		json.Number("0.01e-01"), 1.23e-7, struct{ ID string }{"<item>"}})
}

func BenchmarkCanonicalHistoryHash(b *testing.B) {
	for _, tc := range []struct {
		name  string
		n     int
		value string
	}{
		{"single", 1, "local_value"},
		{"ascii", 2048, "local_value"},
		{"unicode", 2048, "本地结果"},
		{"late_escape", 1, strings.Repeat("fragment", 8192) + "\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			items := make([]any, tc.n)
			for i := range items {
				payload := map[string]any{"status": tc.value, "object_id": fmt.Sprintf("call-%d", i), "ordinal": i}
				items[i] = []any{"result", "local_tool", payload, []any{"call", i}}
			}
			v := []any{"0123456789abcdef", false, items}
			b.ReportAllocs()
			for b.Loop() {
				Hash(v)
			}
		})
	}
}
