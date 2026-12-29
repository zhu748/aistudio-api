//go:build goexperiment.jsonv2

package jsonfields

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
)

// Parse borrows each value from the input rather than allocating a second copy
// of large captures. Keep exactly the raw bytes, not the decoder's transient
// ReadValue return. As with an ordinary map decode, the last key wins.
func Parse(raw []byte) map[string]json.RawMessage {
	fields, _ := parse(raw, false)
	return fields
}

// ParseWithDuplicates also reports repeated decoded top-level names. As with
// Parse, malformed or non-object documents return nil; last occurrences win.
func ParseWithDuplicates(raw []byte) (map[string]json.RawMessage, bool) {
	return parse(raw, true)
}

func parse(raw []byte, detectDuplicates bool) (map[string]json.RawMessage, bool) {
	duplicate := false
	d := jsontext.NewDecoder(bytes.NewBuffer(raw), json.DefaultOptionsV1())
	if t, err := d.ReadToken(); err != nil || t.Kind() != '{' {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for d.PeekKind() != '}' {
		token, err := d.ReadToken()
		if err != nil {
			return nil, false
		}
		key := token.String()
		val, err := d.ReadValue()
		if err != nil {
			return nil, false
		}
		end := int(d.InputOffset())
		if detectDuplicates && !duplicate {
			_, duplicate = fields[key]
		}
		fields[key] = raw[end-len(val) : end : end]
	}
	if _, err := d.ReadToken(); err != nil {
		return nil, false
	}
	if _, err := d.ReadToken(); err != io.EOF {
		return nil, false
	}
	return fields, duplicate
}
