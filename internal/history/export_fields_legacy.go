//go:build !goexperiment.jsonv2

package history

import "encoding/json"

// Retain the copying path for Go builds with GOEXPERIMENT=nojsonv2.
func exportFields(raw []byte) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}
