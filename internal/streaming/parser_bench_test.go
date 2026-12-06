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
