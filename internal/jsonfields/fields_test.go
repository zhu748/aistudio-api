package jsonfields

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestParsePreservesRawObjectFields(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		` { "unicode" : "\u0000\uD83D\uDE00", "nested" : [ { "a" : 1 }, true ], "integer":9007199254740993 } `,
		`{"duplicate":null,"duplicate": {"final":42}, "\u006b": true, "k":false}`,
		"{\"utf8\":\"a\xffb\"}",
		`null`,
		`[]`,
		`{"truncated":[1,2}`,
		`{} {}`,
		`{ "before": 1, }`,
	} {
		var want map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			want = nil
		}
		if got := Parse([]byte(raw)); !reflect.DeepEqual(got, want) {
			t.Errorf("Parse(%q) = %s, want %s", raw, got, want)
		}
	}
}

func TestParseWithDuplicatesPreservesFieldsAndReportsTopLevelNames(t *testing.T) {
	for _, tc := range []struct {
		raw       string
		duplicate bool
	}{
		{`{}`, false},
		{`{"a":1,"a":2}`, true},
		{`{"a":1,"\u0061":2}`, true},
		{`{"A":1,"a":2}`, false},
		{`{"a":{"a":1,"a":2},"b":"a: \"a\""}`, false},
		{"{\"\xff\":1,\"�\":2}", true},
		{`{"a":1,"a":2} trailing`, false},
		{`{"a":1,"a": [}`, false},
		{`{"a":1,"a":2,}`, false},
		{`null`, false},
		{`[]`, false},
	} {
		fields, duplicate := ParseWithDuplicates([]byte(tc.raw))
		if want := Parse([]byte(tc.raw)); !reflect.DeepEqual(fields, want) || duplicate != tc.duplicate {
			t.Errorf("%q: fields=%s duplicates=%v; want fields=%s duplicates=%v", tc.raw, fields, duplicate, want, tc.duplicate)
		}
	}
}
