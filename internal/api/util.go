package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"aistudioapi/internal/requestmemory"
)

// ErrBodyTooLarge indicates the request body exceeded the configured cap.
var ErrBodyTooLarge = errors.New("request body exceeds configured limit")

func decodeBody(r *http.Request, v any) error {
	return decodeBodyLimit(r, v, 8<<20)
}

func decodeBodyLimit(r *http.Request, v any, limit int) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return ErrBodyTooLarge
		}
		return err
	}
	if len(data) > limit {
		return ErrBodyTooLarge
	}
	if len(data) == 0 {
		return nil
	}
	// A management update must not persist a silently altered value.
	if !utf8.Valid(data) {
		return errors.New("request body is not valid UTF-8")
	}
	return json.Unmarshal(data, v)
}

func readBody(r *http.Request) ([]byte, error) {
	if body, ok := r.Context().Value(requestBodyKey{}).(requestBody); ok {
		return body.data, nil
	}
	var data []byte
	var err error
	if mem := requestmemory.FromContext(r.Context()); mem != nil {
		data, err = requestmemory.ReadAllSized(r.Body, int(r.ContentLength), mem.ReserveBody)
	} else {
		data, err = io.ReadAll(r.Body)
	}
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, ErrBodyTooLarge
		}
		return nil, err
	}
	return data, nil
}

type requestBodyKey struct{}

type requestBody struct {
	data           []byte
	onCompatParsed func(map[string]any)
}

func withRequestBody(r *http.Request, data []byte, onCompatParsed func(map[string]any)) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestBodyKey{}, requestBody{data, onCompatParsed}))
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
