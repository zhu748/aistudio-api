package api

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagementJSONPreservesValidUnicodeAndRejectsMalformedText(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"invalid-utf8", "{\"label\":\"A\xffB\"}", ""},
		{"replacement-character", `{"label":"A�B"}`, "A�B"},
		{"unpaired-high-surrogate", `{"label":"\ud800"}`, ""},
		{"unpaired-low-surrogate", `{"label":"\udc00"}`, ""},
		{"valid-surrogate-pair", `{"label":"\ud83d\ude00"}`, "😀"},
		{"escaped-backslash", `{"label":"\\ud800"}`, `\ud800`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("PUT", "/config", strings.NewReader(tc.body))
			var out map[string]string
			err := decodeBody(r, &out)
			if (err != nil) != (tc.want == "") || (err == nil && out["label"] != tc.want) {
				t.Fatalf("decoded %q, want %q, err: %v", out["label"], tc.want, err)
			}
		})
	}
}
