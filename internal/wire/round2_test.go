package wire

import (
	"encoding/json"
	"testing"
)

func TestExtractOuterJSONMultiDocNDJSON(t *testing.T) {
	raw := ")]}'\n{\"a\":1}\n[1,2,3]\n{\"b\":\"two\"}"
	docs := ExtractOuterJSON(raw)
	if len(docs) != 3 {
		t.Fatalf("expected 3 JSON documents from multi-doc NDJSON, got %d: %#v", len(docs), docs)
	}
	if m, ok := docs[0].(map[string]any); !ok || m["a"] != json.Number("1") {
		t.Fatalf("doc[0] mismatch: %#v", docs[0])
	}
	if arr, ok := docs[1].([]any); !ok || len(arr) != 3 {
		t.Fatalf("doc[1] mismatch: %#v", docs[1])
	}
	if m, ok := docs[2].(map[string]any); !ok || m["b"] != "two" {
		t.Fatalf("doc[2] mismatch: %#v", docs[2])
	}
}
