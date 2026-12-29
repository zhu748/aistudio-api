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
		d := Discovery{models: []map[string]any{{"id": "public-fixture", "supportedGenerationMethods": tc.methods}}}
		if got := d.ListModelsResponse()[0]["supportedGenerationMethods"]; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("catalog methods %v: got %#v, want %#v", tc.methods, got, tc.want)
		}
	}
}

func TestCatalogProjectionDefaultsAndOwnership(t *testing.T) {
	d := &Discovery{models: []map[string]any{nil, {
		"id": "shown", "aliases": []string{"alias"}, "version": "  ",
		"temperature": 0, "inputTokenLimit": nil, "topK": 0,
		"supportedGenerationMethods": []string{"countTokens", "createCachedContent"},
	}}}
	d.reindexLocked()
	want := map[string]any{
		"name": "models/shown", "displayName": "shown", "version": "001",
		"description": "Google shown model", "inputTokenLimit": nil, "outputTokenLimit": 8192,
		"temperature": 0, "topK": 0, "topP": 0.95, "supportedGenerationMethods": []string{"countTokens"},
	}
	list := d.ListModelsResponse()
	if len(list) != 1 || !reflect.DeepEqual(list[0], want) {
		t.Fatalf("list = %#v", list)
	}
	list[0]["displayName"] = "changed"
	list[0]["supportedGenerationMethods"].([]string)[0] = "changed"
	alias, ok := d.GetModel("models/ALIAS")
	want["name"] = "models/ALIAS"
	if !ok || !reflect.DeepEqual(alias, want) {
		t.Fatalf("alias = %#v, found = %t", alias, ok)
	}
	alias["supportedGenerationMethods"].([]string)[0] = "changed"
	if methods := d.GetCachedModelInfo("shown")["supportedGenerationMethods"]; !reflect.DeepEqual(methods, []string{"countTokens", "createCachedContent"}) {
		t.Fatalf("cached methods = %#v", methods)
	}
}

func TestRawCatalogSnapshotsOwnMetadata(t *testing.T) {
	d := &Discovery{models: []map[string]any{{
		"id": "fixture", "aliases": []string{"fixture-alias"},
		"metadata": map[string]any{"levels": []any{1, 2}},
	}}}
	d.reindexLocked()
	d.Models()[0]["aliases"].([]string)[0] = "changed"
	d.GetCachedModelInfo("fixture-alias")["metadata"].(map[string]any)["levels"].([]any)[0] = 99
	fresh := d.GetCachedModelInfo("fixture")
	if got := fresh["aliases"].([]string)[0]; got != "fixture-alias" {
		t.Errorf("catalog alias changed through Models(): %s", got)
	}
	if got := fresh["metadata"].(map[string]any)["levels"].([]any)[0]; got != 1 {
		t.Errorf("nested metadata changed through GetCachedModelInfo(): %v", got)
	}
}
