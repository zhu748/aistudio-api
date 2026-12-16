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

func TestSchemaPointerResolution(t *testing.T) {
	target := map[string]any{"type": "integer", "description": "from target"}
	defs := map[string]any{"a/b": []any{
		map[string]any{"~1": map[string]any{"~": map[string]any{"": target}}},
		map[string]any{"$ref": "#/$defs/a~1b/1"},
	}}
	for _, tc := range []struct {
		ref, description, want string
	}{
		{"#/$defs/a~1b/0/~01/~0/", "  ", "from target"},
		{"#/$defs/a~1b/0/~01/~0/", "override", "override"},
		{"#/$defs/a~1b/1", "", ""},        // cycle
		{"#/$defs/a~1b/2", "", ""},        // missing index
		{"#/$defs/a~1b/0/~1/~0/", "", ""}, // slash is not the literal ~1
		{"other#/$defs/a~1b/0/~01/~0/", "", ""},
	} {
		schema := map[string]any{"$ref": tc.ref, "$defs": defs, "description": tc.description}
		out := EncodeResponseSchema(schema, "")
		if tc.want == "" {
			raw, err := json.Marshal(schema)
			if err != nil {
				t.Fatal(err)
			}
			tc.want = responseSchemaNote + string(raw)
		} else if out[wire.SchemaType] != 3 {
			t.Errorf("%s: missing integer target: %v", tc.ref, out)
		}
		if len(out) <= wire.SchemaDescription || out[wire.SchemaDescription] != tc.want {
			t.Errorf("%s: got %v, want %s", tc.ref, out, tc.want)
		}
	}
}
