package transport

import (
	"encoding/json"
	"testing"
)

func TestDecodeJSONRequiresOneCompleteDocument(t *testing.T) {
	for _, input := range []string{`[1] garbage`, `[1] [2]`, `[1] null`, `[1] {`, `[1]` + "\u00a0"} {
		var dst []any
		if err := DecodeJSON([]byte(input), &dst); err == nil {
			t.Errorf("accepted invalid JSON %q", input)
		}
	}
	var dst []any
	if err := DecodeJSON([]byte("[9007199254740993] \r\n\t"), &dst); err != nil {
		t.Fatal(err)
	}
	if len(dst) != 1 || dst[0] != json.Number("9007199254740993") {
		t.Fatalf("number precision lost: %#v", dst)
	}
}
