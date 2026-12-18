package waa

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMintProofWithPromptTierAndPayload(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		tier          string
		wantG1Tier    string
		digest        string
		pagePrompt    string
		wireContents  []any
		wantHasWire   bool
		wantHasPrompt bool
	}{
		{
			name:          "pro_trial omits wireContents when digest present",
			tier:          "Pro_Trial",
			wantG1Tier:    "TIER1",
			digest:        "abc123",
			pagePrompt:    "hello prompt",
			wireContents:  []any{map[string]any{"role": "user"}},
			wantHasWire:   false,
			wantHasPrompt: true,
		},
		{
			name:          "pro-trial variant maps to TIER1",
			tier:          "pro-trial",
			wantG1Tier:    "TIER1",
			digest:        "def456",
			pagePrompt:    "hi",
			wantHasWire:   false,
			wantHasPrompt: true,
		},
		{
			name:          "trialpro variant maps to TIER1",
			tier:          "trialpro",
			wantG1Tier:    "TIER1",
			digest:        "ghi789",
			pagePrompt:    "yo",
			wantHasWire:   false,
			wantHasPrompt: true,
		},
		{
			name:          "trial_pro variant maps to TIER1",
			tier:          "trial_pro",
			wantG1Tier:    "TIER1",
			digest:        "jkl012",
			pagePrompt:    "yo2",
			wantHasWire:   false,
			wantHasPrompt: true,
		},
		{
			name:          "legacy call without digest includes wireContents",
			tier:          "ultra",
			wantG1Tier:    "TIER2",
			digest:        "",
			pagePrompt:    "",
			wireContents:  []any{map[string]any{"role": "user", "text": "raw"}},
			wantHasWire:   true,
			wantHasPrompt: false,
		},
		{
			name:          "free maps to TIER0",
			tier:          "free",
			wantG1Tier:    "TIER0",
			digest:        "mno345",
			pagePrompt:    "free prompt",
			wantHasWire:   false,
			wantHasPrompt: true,
		},
	}

	cookies := map[string]string{"SAPISID": "test-sapisid"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var gotPayload map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
					t.Errorf("decode payload: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":        true,
					"proof":     "!proof-" + tc.tier,
					"poolState": "cold",
					"acquireMs": 1234,
					"mintMs":    12,
					"recreated": true,
					"headers":   map[string]string{"x-test": "1"},
				})
			}))
			defer srv.Close()

			signer := NewSigner(srv.URL, "")
			signer.cacheTTL = time.Minute
			res, err := signer.MintProofWithPrompt(context.Background(), cookies, "0", tc.tier, "gemini-test", tc.digest, tc.pagePrompt, tc.wireContents, "")
			if err != nil {
				t.Fatalf("MintProofWithPrompt error: %v", err)
			}
			if got := gotPayload["g1Tier"]; got != tc.wantG1Tier {
				t.Fatalf("g1Tier = %v, want %v", got, tc.wantG1Tier)
			}
			_, hasWire := gotPayload["wireContents"]
			if hasWire != tc.wantHasWire {
				t.Fatalf("has wireContents = %v, want %v (payload=%v)", hasWire, tc.wantHasWire, gotPayload)
			}
			gotPrompt, hasPrompt := gotPayload["pagePrompt"]
			if hasPrompt != tc.wantHasPrompt {
				t.Fatalf("has pagePrompt = %v, want %v (payload=%v)", hasPrompt, tc.wantHasPrompt, gotPayload)
			}
			if tc.wantHasPrompt && gotPrompt != tc.pagePrompt {
				t.Fatalf("pagePrompt = %v, want %v", gotPrompt, tc.pagePrompt)
			}
			if res.PoolState != "cold" || res.AcquireMs != 1234 || res.MintMs != 12 || !res.Recreated {
				t.Fatalf("unexpected MintResult timing fields: %+v", res)
			}

			if tc.digest != "" {
				cached, err := signer.MintProofWithPrompt(context.Background(), cookies, "0", tc.tier, "gemini-test", tc.digest, tc.pagePrompt, tc.wireContents, "")
				if err != nil {
					t.Fatalf("cached MintProofWithPrompt error: %v", err)
				}
				if cached.PoolState != "cache" {
					t.Fatalf("cached PoolState = %q, want %q", cached.PoolState, "cache")
				}
			}
		})
	}
}
