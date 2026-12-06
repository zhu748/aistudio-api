package domain

import (
	"context"
	"fmt"
	"testing"
)

func TestAsErrorAndClassifyWrappedErrors(t *testing.T) {
	wrapped := fmt.Errorf("outer: %w", UsageLimitf("quota exceeded"))
	got := AsError(wrapped)
	if got.Kind != KindUsageLimit || got.Status != 429 {
		t.Fatalf("AsError failed to unwrap domain error: %+v", got)
	}

	wrappedTimeout := fmt.Errorf("upstream call: %w", context.DeadlineExceeded)
	status, _, statusStr := ClassifyPayload(wrappedTimeout)
	if status != 504 || statusStr != "DEADLINE_EXCEEDED" {
		t.Fatalf("ClassifyPayload wrapped DeadlineExceeded = (%d, %s), want (504, DEADLINE_EXCEEDED)", status, statusStr)
	}
}
