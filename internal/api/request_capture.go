package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/upstreamdump"
)

const (
	maxStoredPayload   = 256 << 10
	maxLegacyDumpBytes = 1 << 20
)

// Capture only what can be structurally redacted. A raw prefix or a failed
// JSON parse cannot safely redact credentials stored as nested JSON values.
func safeHistoryBody(raw []byte) (body json.RawMessage, prefix string, truncated bool) {
	if len(raw) > maxStoredPayload {
		return nil, "", true
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || !utf8.Valid(raw) || (raw[0] != '{' && raw[0] != '[') {
		return nil, "", false
	}
	masked, ok := logging.MaskJSONBytes(raw)
	if !ok {
		return nil, "", false
	}
	if len(masked) > maxStoredPayload {
		return nil, truncateUTF8(masked, maxStoredPayload), true
	}
	return json.RawMessage(masked), "", false
}

func (s *Server) legacyCaptureDir() string {
	dir := config.Logging().DumpDir
	if dir == "" {
		dir = strings.TrimSpace(s.Settings.DumpDir)
	}
	if dir == "" {
		dir = "dumps" // Default directory in the Python branch.
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(s.Settings.DataDir, dir)
	}
	return dir
}

// Python kept a structurally redacted body separate from the optional
// verbatim client_request.body. Project only the former into the Go view.
// Never import the raw capture or any client-supplied query or opaque header.
func readLegacyCapture(dir string, rec history.Record) (history.Record, bool) {
	if !upstreamdump.IsValidRequestID(rec.RequestID) || rec.Result == "running" {
		return rec, false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return rec, false
	}
	defer root.Close()
	name := rec.RequestID + ".json"
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxLegacyDumpBytes {
		return rec, false
	}
	file, err := root.Open(name)
	if err != nil {
		return rec, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxLegacyDumpBytes || !os.SameFile(before, info) {
		return rec, false
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxLegacyDumpBytes+1))
	if err != nil || len(raw) > maxLegacyDumpBytes || !utf8.Valid(raw) {
		return rec, false
	}
	var dump struct {
		RequestID string          `json:"req_id"`
		Body      json.RawMessage `json:"body"`
		Truncated bool            `json:"request_body_truncated"`
		Client    struct {
			Source    string          `json:"source"`
			HTTP      string          `json:"http_version"`
			Headers   json.RawMessage `json:"headers"`
			BodyBytes int             `json:"body_bytes"`
			Complete  *bool           `json:"complete"`
			Truncated bool            `json:"truncated"`
		} `json:"client_request"`
	}
	if err := json.Unmarshal(raw, &dump); err != nil || dump.RequestID != rec.RequestID {
		return rec, false
	}
	var prefix string
	rec.Payload, prefix, rec.ClientBodyTruncated = safeHistoryBody(dump.Body)
	if len(rec.Payload) == 0 && prefix == "" {
		return rec, false
	}
	rec.ClientBody = prefix
	rec.ClientHeaders = nil
	rec.ClientBodyBytes = len(dump.Body)
	rec.ClientBodyTruncated = rec.ClientBodyTruncated || dump.Truncated
	if dump.Client.Source == "client" {
		switch dump.Client.HTTP {
		case "HTTP/1.0", "HTTP/1.1", "HTTP/2", "HTTP/2.0", "HTTP/3", "HTTP/3.0", "1.0", "1.1", "2", "2.0", "3", "3.0":
			rec.ClientHTTPVersion = dump.Client.HTTP
		}
		rec.ClientBodyBytes = max(0, dump.Client.BodyBytes)
		rec.ClientBodyTruncated = rec.ClientBodyTruncated || dump.Client.Truncated ||
			(dump.Client.Complete != nil && !*dump.Client.Complete)
		var headers [][2]string
		if json.Unmarshal(dump.Client.Headers, &headers) == nil {
			for _, h := range headers {
				if !strings.EqualFold(h[0], "content-type") {
					continue
				}
				media, _, err := mime.ParseMediaType(h[1])
				if err == nil && (media == "application/json" || media == "application/octet-stream") {
					rec.ClientHeaders = [][2]string{{"Content-Type", media}}
					break
				}
			}
		}
	}
	// The history path is normally path-only. Enforce that on imported rows.
	rec.Path, _, _ = strings.Cut(rec.Path, "?")
	rec.Path = logging.RedactText(rec.Path)
	return rec, true
}

func (s *Server) legacyCaptureEnabled(r *http.Request) bool {
	return s.Settings.ReadLegacyClientDumps && s.isAdminPasswordSession(r)
}

// Re-mask on read, including records saved by older versions. Prefer the
// legacy text when both fields are present. It can be a truncated prefix,
// so check it before attempting to decode a potentially large JSON tree.
func maskedClientBody(raw json.RawMessage, text string) []byte {
	if text != "" {
		raw = []byte(text)
		if !json.Valid(raw) {
			// Only reuse the private copy, never the caller's payload.
			return append(raw[:0], logging.RedactText(text)...)
		}
	}
	if len(raw) == 0 {
		return nil
	}
	if masked, ok := logging.MaskJSONBytes(raw); ok {
		return masked
	}
	return []byte(logging.RedactText(string(raw)))
}
