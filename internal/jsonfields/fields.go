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
	d := jsontext.NewDecoder(bytes.NewBuffer(raw), json.DefaultOptionsV1())
	if t, err := d.ReadToken(); err != nil || t.Kind() != '{' {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for d.PeekKind() != '}' {
		token, err := d.ReadToken()
		if err != nil {
			return nil
		}
		key := token.String()
		val, err := d.ReadValue()
		if err != nil {
			return nil
		}
		end := int(d.InputOffset())
		fields[key] = raw[end-len(val) : end : end]
	}
	if _, err := d.ReadToken(); err != nil {
		return nil
	}
	if _, err := d.ReadToken(); err != io.EOF {
		return nil
	}
	return fields
}
