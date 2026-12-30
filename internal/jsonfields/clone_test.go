package jsonfields

import (
	"reflect"
	"testing"
)

func TestCloneMapRetainsConcreteTypesButOwnsNestedValues(t *testing.T) {
	if CloneMap(nil) != nil || CloneMap(map[string]any{}) == nil {
		t.Fatal("changed nil vs empty")
	}
	base := func() map[string]any {
		return map[string]any{
			"items": []any{map[string]any{"counts": map[string]int{"x": 1}}, []string{"tag"}, []int{2}},
			"nil":   []string(nil),
		}
	}
	input := base()
	copy := CloneMap(input)
	if !reflect.DeepEqual(copy, input) {
		t.Fatalf("clone type/value mismatch: %#v", copy)
	}
	items := copy["items"].([]any)
	items[0].(map[string]any)["counts"].(map[string]int)["x"] = 9
	items[1].([]string)[0] = "changed"
	items[2].([]int)[0] = 9
	copy["added"] = true
	if !reflect.DeepEqual(input, base()) {
		t.Fatalf("clone changed source: %#v", input)
	}
}
