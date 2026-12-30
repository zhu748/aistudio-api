package jsonfields

import (
	"maps"
	"slices"
)

// CloneMap detaches an acyclic JSON-shaped diagnostic map, including the
// concrete counter maps and slices used by telemetry. Nil stays nil.
func CloneMap(m map[string]any) map[string]any {
	dst := maps.Clone(m)
	for k, v := range dst {
		dst[k] = cloneValue(v)
	}
	return dst
}

func cloneValue(v any) any {
	switch v := v.(type) {
	case map[string]any:
		return CloneMap(v)
	case map[string]int:
		return maps.Clone(v)
	case []any:
		dst := slices.Clone(v)
		for i, x := range dst {
			dst[i] = cloneValue(x)
		}
		return dst
	case []string:
		return slices.Clone(v)
	case []int:
		return slices.Clone(v)
	default:
		return v
	}
}
