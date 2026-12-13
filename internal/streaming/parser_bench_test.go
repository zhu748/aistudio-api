package streaming

import (
	"strings"
	"testing"
)

func BenchmarkRecoverTruncatedJSON(b *testing.B) {
	fragment := `[[[[[[null,"visible",null,"{}"],[null,"` + strings.Repeat("a", 1<<20)
	b.SetBytes(int64(len(fragment)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := repairTruncatedJSON(fragment); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFeedJSONRow(b *testing.B) {
	plain := strings.Repeat("abcdefgh", 8192)
	for _, tc := range []struct {
		name, text string
		step       int
	}{
		{"short", "hello world", 0},
		{"short-escaped", `中文\uD83D\uDE04\n\t`, 0},
		{"64KiB", plain, 0},
		{"64KiB-escaped-end", plain + `\uD83D\uDE04`, 0},
		{"64KiB-escaped-dense", strings.Repeat(`\u00E9\t`, 8192), 0},
		{"1MiB", strings.Repeat(plain, 16), 0},
		{"1MiB-fragmented", strings.Repeat(plain, 16), 64 << 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			raw := []byte(")]}'\n" + `[[[null,"` + tc.text + `"]]]`)
			step := tc.step
			if step == 0 {
				step = len(raw)
			}
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				p := New(2 << 20)
				rows := 0
				for i := 0; i < len(raw); i += step {
					got, err := p.Feed(raw[i:min(i+step, len(raw))])
					if err != nil {
						b.Fatal(err)
					}
					rows += len(got)
				}
				if rows != 1 {
					b.Fatalf("got %d rows", rows)
				}
			}
		})
	}
}
