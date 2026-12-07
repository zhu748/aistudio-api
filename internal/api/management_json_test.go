package api

import (
	"bytes"
	"net/http/httptest"
	"testing"
)

func TestManagementJSONDoesNotSilentlyReplaceCorruptText(t *testing.T) {
	for _, tc := range []struct {
		body    []byte
		invalid bool
	}{{[]byte("{\"label\":\"A\xffB\"}"), true}, {[]byte(`{"label":"A�B"}`), false}} {
		r := httptest.NewRequest("PUT", "/config", bytes.NewReader(tc.body))
		var out map[string]string
		err := decodeBody(r, &out)
		if (err != nil) != tc.invalid {
			t.Errorf("invalid=%t err=%v", tc.invalid, err)
		}
		if !tc.invalid && out["label"] != "A�B" {
			t.Error("valid replacement character was not preserved")
		}
	}
}
