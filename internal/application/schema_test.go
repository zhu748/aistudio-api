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

func TestCompactSchemaAndTranscriptValues(t *testing.T) {
	n := json.Number("9007199254740993")
	bad := json.Number("00")
	row := EncodeSchemaToWire(map[string]any{"type": "string", "enum": []any{nil, "", bad, "<&>", n, false}})
	if got := wire.CompactJSON(wire.GetAt(row, wire.SchemaEnum)); got != `["<&>","9007199254740993","false"]` || wire.GetAt(row, wire.SchemaNullable) != true {
		t.Fatalf("unexpected enum: %#v", row)
	}
	if got := compatTranscript("tool_result", "f", "", []any{n, "<&>\n"}); got != `{"tool_result":{"name":"f","id":null,"payload":[9007199254740993,"<&>\n"]}}` {
		t.Fatalf("transcript: %q", got)
	}
	if got := compatTranscript("tool_result", "f", "id", bad); got != "f" {
		t.Fatalf("encoding error: %q", got)
	}
}

func TestSchemaTypeAndSlotBoundaries(t *testing.T) {
	for _, tc := range []struct {
		schema map[string]any
		want   string
	}{
		{map[string]any{"type": []string{" ", " NULL ", "Int", "float"}}, "[3,null,null,true]"},
		{map[string]any{"type": []any{false, "other", "string", "null"}, "const": false}, `[4,null,null,true,["false"]]`},
		{map[string]any{"type": "null", "items": true}, "[5,null,null,true,null,[6]]"},
		{map[string]any{"type": "bool", "enum": []any{nil, "x"}}, `[4,null,null,true,["x"]]`},
		{map[string]any{"enum": []any{nil, 2, json.Number("3e0")}}, `[2,null,null,true,["2","3e0"]]`},
		{map[string]any{"oneOf": []any{false}}, "[]"},
		{map[string]any{"anyOf": []any{map[string]any{"type": "string"}}}, "[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[1]]]"},
		{map[string]any{"properties": map[string]any{}, "min_items": 0}, "[6,null,null,null,null,null,[],null,null,null,null,null,null,null,null,null,null,null,null,null,null,0,[]]"},
	} {
		if got := wire.CompactJSON(EncodeSchemaToWire(tc.schema)); got != tc.want {
			t.Errorf("%v: got %s, want %s", tc.schema, got, tc.want)
		}
	}
	schema := map[string]any{"type": "string"}
	first := EncodeResponseSchema(schema, "note")
	second := EncodeResponseSchema(schema, "another")
	first[wire.SchemaType] = 5
	if wire.CompactJSON(second) != `[1,null,"another"]` || wire.CompactJSON(schema) != `{"type":"string"}` {
		t.Fatalf("response schemas must be independent: %v, %v", second, schema)
	}
}

func TestSchemaBranchLists(t *testing.T) {
	type schema = map[string]any
	str, num := schema{"type": "string"}, schema{"type": "integer"}
	null := schema{"type": []any{"NuLl"}}
	for _, tc := range []struct {
		input schema
		want  string
	}{
		{schema{"one_of": []any{str, null, false, num, str}}, "[null,null,null,true,null,null,null,null,null,null,null,null,null,null,null,null,[[1],[3],[1]]]"},
		{schema{"any_of": []any{null, null}}, "[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[6,null,null,true],[6,null,null,true]]]"},
		{schema{"oneOf": []any{schema{"type": []any{"null", "string"}}, num}}, "[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[1,null,null,true],[3]]]"},
		{schema{"anyOf": []any{schema{"type": "null"}, schema{"$ref": "#/$defs/k"}}, "$defs": schema{"k": num}}, "[3,null,null,true]"},
		{schema{"oneOf": []any{null, schema(nil)}}, "[6,null,null,true]"},
		{schema{"prefixItems": []any{false, null}}, "[5,null,null,null,null,[6,null,null,true]]"},
		{schema{"prefixItems": []any{nil, str, "junk", null, num, num}}, "[5,null,null,null,null,[null,null,null,true,null,null,null,null,null,null,null,null,null,null,null,null,null,[[1],[3],[3]]]]"},
		{schema{"prefixItems": []any{str, null}, "items": true}, "[5,null,null,null,null,[6]]"},
	} {
		before := wire.CompactJSON(tc.input)
		if got := wire.CompactJSON(EncodeSchemaToWire(tc.input)); got != tc.want {
			t.Errorf("%s: got %s, want %s", before, got, tc.want)
		}
		if wire.CompactJSON(tc.input) != before {
			t.Errorf("modified input: %s", before)
		}
	}
}

func TestSchemaPointerPercentEncodedURIFragment(t *testing.T) {
	schema := map[string]any{
		"$ref": "#/$defs/%E6%A8%A1%E5%9E%8B%20Name+%25",
		"$defs": map[string]any{
			"模型 Name+%": map[string]any{"type": "integer", "minimum": 2},
		},
	}
	assert := func(out []any) {
		t.Helper()
		if min, ok := asInt(wire.GetAt(out, wire.SchemaMinimum)); wire.GetAt(out, wire.SchemaType) != 3 || !ok || min != 2 {
			t.Fatalf("valid URI fragment did not resolve to the schema: %v", out)
		}
	}
	assert(EncodeResponseSchema(schema, ""))
	decl, err := EncodeFunctionDeclaration(map[string]any{"name": "lookup", "parameters": schema})
	if err != nil {
		t.Fatal(err)
	}
	assert(decl[2].([]any))
}
