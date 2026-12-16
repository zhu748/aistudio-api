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

func TestErrorEnvelopeCodes(t *testing.T) {
	for _, tc := range []struct {
		raw              string
		code             int
		valid            bool
		standaloneStatus int
	}{
		{"3", 3, true, 400}, {"503", 503, true, 503},
		{"0", 0, true, 0}, {"2", 2, true, 0},
		{"3.0", 0, false, 0}, {"3e0", 0, false, 0}, {`"3"`, 0, false, 0},
		{"true", 0, false, 0}, {"null", 0, false, 0}, {"9223372036854775808", 0, false, 0},
	} {
		obj := fmt.Sprintf(`{"error":{"code":%s,"message":"bad"}}`, tc.raw)
		arr := fmt.Sprintf(`[null,[%s,"bad"]]`, tc.raw)
		for _, body := range []string{obj, arr} {
			// A malformed array pair is skipped; an object's message stands on its own.
			want := "bad"
			if body == arr && !tc.valid {
				want = body
			}
			if code, ok, msg := ParseUpstreamGRPCError(body); code != tc.code || ok != tc.valid || msg != want {
				t.Errorf("parse %s = (%d, %t, %q), want (%d, %t, %q)", body, code, ok, msg, tc.code, tc.valid, want)
			}
			got := ClassifyStandaloneError(body)
			if tc.standaloneStatus == 0 {
				if got != nil {
					t.Errorf("standalone %s = %+v, want nil", body, got)
				}
			} else if got == nil || got.Status != tc.standaloneStatus || got.GRPC != tc.code {
				t.Errorf("standalone %s = %#v, want HTTP %d, code %d", body, got, tc.standaloneStatus, tc.code)
			}
		}
	}
}
