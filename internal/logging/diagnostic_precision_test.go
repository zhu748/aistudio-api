package logging

import (
	"strings"
	"testing"
)

func TestRedactingDiagnosticJSONPreservesUnrelatedNumbers(t *testing.T) {
	masked, ok := MaskJSONBytes([]byte("  {\"reference_id\":9007199254740993,\"password\":\"test-only\"} \n"))
	if !ok || !strings.Contains(string(masked), "9007199254740993") || strings.Contains(string(masked), "test-only") {
		t.Fatalf("masked diagnostic changed data: %s (%v)", masked, ok)
	}
	for _, tail := range []string{"[]", " trailing", "\v"} {
		if _, ok := MaskJSONBytes([]byte("{}" + tail)); ok {
			t.Fatalf("accepted trailing %q", tail)
		}
	}
}
