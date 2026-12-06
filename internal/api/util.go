package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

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
	return json.Unmarshal(data, v)
}

func readBody(r *http.Request) ([]byte, error) {
	if data, ok := r.Context().Value(requestBodyKey{}).([]byte); ok {
		return data, nil
	}
	var data []byte
	var err error
	if mem := requestmemory.FromContext(r.Context()); mem != nil {
		if r.ContentLength > 0 {
			if err := mem.ReserveBody(int(r.ContentLength)); err != nil {
				return nil, err
			}
		}
		data, err = requestmemory.ReadAll(r.Body, mem.ReserveBody)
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

func withRequestBody(r *http.Request, data []byte) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestBodyKey{}, data))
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
