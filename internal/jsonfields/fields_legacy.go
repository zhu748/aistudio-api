//go:build !goexperiment.jsonv2

package jsonfields

import "encoding/json"

// Parse retains the copying path for Go builds with GOEXPERIMENT=nojsonv2.
func Parse(raw []byte) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}
