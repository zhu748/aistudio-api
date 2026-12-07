package gateway

import (
	"reflect"
	"testing"
)

func TestPublicModelMetadataDoesNotInventSupportedMethods(t *testing.T) {
	for _, tc := range []struct {
		methods any
		want    []string
	}{
		{nil, []string{"generateContent", "countTokens"}},
		{[]any{}, []string{"generateContent", "countTokens"}},
		{[]any{"batchGenerateContent", "createCachedContent"}, []string{}},
		{[]any{"batchGenerateContent", "countTokens"}, []string{"countTokens"}},
	} {
		row := formatModelEntry(map[string]any{"id": "public-fixture", "supportedGenerationMethods": tc.methods})
		if got := row["supportedGenerationMethods"]; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("catalog methods %v: got %#v, want %#v", tc.methods, got, tc.want)
		}
	}
}
