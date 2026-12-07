package upstreamdump

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSnapshotHeaderMaskUsesFieldNames(t *testing.T) {
	masked, err := json.Marshal(sanitizeHeaders([][2]string{{"X-Custom-Token", "synthetic-private-value"}, {"X-Page-Token", "visible-cursor"}}))
	if err != nil || strings.Contains(string(masked), "synthetic-private-value") || !strings.Contains(string(masked), "visible-cursor") {
		t.Fatalf("header mask: %s (%v)", masked, err)
	}
}
