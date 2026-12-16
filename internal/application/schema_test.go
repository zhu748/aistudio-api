package application

import (
	"encoding/json"
	"testing"

	"aistudioapi/internal/wire"
)

func TestNestedSchemaNotes(t *testing.T) {
	for _, tc := range []struct {
		key            string
		value          any
		tool, response bool
	}{
		{"$ref", "#/$defs/label", true, false},
		{"$ref", "#/$defs/missing", true, true},
		{"additionalProperties", false, false, false},
		{"additional_properties", true, true, true},
		{"additionalProperties", nil, true, true},
		{"exclusive_minimum", 0, true, true},
		{"enum", []string{"a", ""}, true, true},
		{"enum", []any{nil, []any{}, map[string]any{}, ""}, true, true},
		{"enum", []any{nil, " ", 0, false}, false, false},
		{"enum", []any{map[string]any{"minContains": 1}}, true, true},
		{"enum", []any{[]any{""}}, false, false},
		{"enum", []any{map[string]any{"enum": []any{""}}}, true, true},
		{"example", []string{""}, false, false},
		{"example", []any{""}, false, false},
	} {
		schema := map[string]any{
			"description": "sample",
			"$defs":       map[string]any{"label": map[string]any{"type": "string"}},
			"anyOf":       []any{map[string]any{tc.key: tc.value}},
		}
		raw, err := json.Marshal(schema)
		if err != nil {
			t.Fatal(err)
		}
		decl, err := EncodeFunctionDeclaration(map[string]any{"name": "lookup", "description": "sample", "parameters": schema})
		if err != nil {
			t.Fatal(err)
		}
		check := func(got any, prefix string, note bool) {
			t.Helper()
			want := "sample"
			if note {
				want += "\n" + prefix + string(raw)
			}
			if got != want {
				t.Errorf("%s=%v: got %q, want %q", tc.key, tc.value, got, want)
			}
		}
		check(decl[1], toolArgumentsSchemaNote, tc.tool)
		check(EncodeResponseSchema(schema, "")[wire.SchemaDescription], responseSchemaNote, tc.response)
	}
}
