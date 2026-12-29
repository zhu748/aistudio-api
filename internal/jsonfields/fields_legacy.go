//go:build !goexperiment.jsonv2

package jsonfields

import (
	"bytes"
	"encoding/json"
	"io"
)

// Parse retains the copying path for Go builds with GOEXPERIMENT=nojsonv2.
func Parse(raw []byte) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}

// ParseWithDuplicates retains the same last-member-wins decoding, collecting
// duplicate top-level names from the token stream on legacy builds.
func ParseWithDuplicates(raw []byte) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	duplicate := false
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return nil, false
		}
		name, ok := token.(string)
		if !ok {
			return nil, false
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, false
		}
		_, repeated := fields[name]
		duplicate = duplicate || repeated
		fields[name] = value
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, false
	}
	return fields, duplicate
}
