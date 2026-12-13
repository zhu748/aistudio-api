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

func TestStandaloneErrorEnvelope(t *testing.T) {
	for _, body := range []string{
		" \t)]}'\n[ \t\r\nnull, [3,\"invalid\"]]",
		`[,[3,"invalid",{}]]`,
		`{"error":{"code":3,"message":"invalid"}}`,
		// The first document is still checked when later data follows.
		"[null,[3,\"invalid\"]]\n[]",
	} {
		if got := ClassifyStandaloneError(body); got == nil || got.Status != 400 || got.GRPC != 3 || got.Message != "invalid" {
			t.Errorf("standalone %q: got %+v", body, got)
		}
	}
	for _, body := range []string{
		`[[null,[3,"nested"]]]`, `[ [],[3,"nested"]]`, `["null",[3,"string"]]`,
		`[null,[3,"extra"],1]`, `[null,[3,"unfinished"]`, `[ ,[3,"not omitted"]]`,
		`{"error":{"code":3,"message":"extra"},"data":0}`,
	} {
		if got := ClassifyStandaloneError(body); got != nil {
			t.Errorf("non-error %q: got %+v", body, got)
		}
	}
}
