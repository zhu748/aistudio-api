package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"aistudioapi/internal/application"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/requestctx"
)

func (s *Server) handleCompat(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/v1/request-resume":
		s.handleResume(w, r)
	case path == "/v1/chat/completions":
		s.handleOpenAIChat(w, r)
	case path == "/v1/responses":
		s.handleResponses(w, r)
	case path == "/v1/messages":
		s.handleClaudeMessages(w, r)
	case path == "/v1/messages/count_tokens":
		s.handleClaudeCountTokens(w, r)
	case path == "/v1/models":
		s.handleCompatModels(w, r)
	case strings.HasPrefix(path, "/v1/models/"):
		s.handleCompatModel(w, r)
	default:
		s.writeCompatError(w, r, 404, "Not found", "not_found_error")
	}
}

func streamRequested(raw map[string]any) bool {
	b, _ := application.CompatStreamFlag(raw["stream"])
	return b
}

func compatTruthy(v any) bool {
	if flag, ok := v.(bool); ok {
		return flag
	}
	if s, ok := v.(string); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "1", "true", "yes", "on", "y", "t":
			return true
		}
	}
	return false
}

func (s *Server) handleOpenAIChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeCompatError(w, r, 405, "Method not allowed", "")
		return
	}
	body, err := readBody(r)
	if err != nil {
		rejectResume(r.Context())
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeCompatError(w, r, 413, "Request body exceeds configured limit", "invalid_request_error")
			return
		}
		s.writeCompatError(w, r, 400, "Unable to read request body", "invalid_request_error")
		return
	}
	raw, err := application.ParseRawMap(body)
	if err != nil {
		rejectResume(r.Context())
		s.writeCompatError(w, r, 400, err.Error(), "invalid_request_error")
		return
	}
	if err := application.NormalizeGenerationShape(raw, application.ChatCompletionShape); err != nil {
		rejectResume(r.Context())
		s.writeCompatError(w, r, http.StatusBadRequest, err.Error(), "")
		return
	}
	requestctx.RecordRequestedParameters(r.Context(), raw)
	req, model, err := s.Service.OpenAIRequestFromObject(r.Context(), raw)
	if err != nil {
		rejectResume(r.Context())
		status, message, _ := domain.ClassifyPayload(err)
		s.writeCompatError(w, r, status, message, "")
		return
	}
	activateResume(r.Context())
	includeUsage := false
	if opts, ok := raw["stream_options"].(map[string]any); ok {
		includeUsage = compatTruthy(opts["include_usage"])
	}
	anti := parseAntiTruncationHeader(r)
	if streamRequested(raw) {
		s.serveModelStream(w, r, req, anti, model, includeUsage)
		return
	}
	r = r.WithContext(application.WithUnaryChatPrefix(r.Context(), &application.UnaryChatPrefix{}))
	s.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
		return s.Service.GenerateContent(ctx, req.Model, req, anti)
	}, func(resp map[string]any) any {
		return application.OpenAIResponseWithContext(r.Context(), resp, model, application.ExtractStopSequences(req)...)
	})
}

func (s *Server) handleClaudeMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeCompatError(w, r, 405, "Method not allowed", "")
		return
	}
	body, err := readBody(r)
	if err != nil {
		rejectResume(r.Context())
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeCompatError(w, r, 413, "Request body exceeds configured limit", "invalid_request_error")
			return
		}
		s.writeCompatError(w, r, 400, "Unable to read request body", "invalid_request_error")
		return
	}
	raw, err := application.ParseRawMap(body)
	if err != nil {
		rejectResume(r.Context())
		s.writeCompatError(w, r, 400, err.Error(), "invalid_request_error")
		return
	}
	if err := application.NormalizeGenerationShape(raw, application.ClaudeMessageShape); err != nil {
		rejectResume(r.Context())
		s.writeCompatError(w, r, http.StatusBadRequest, err.Error(), "")
		return
	}
	requestctx.RecordRequestedParameters(r.Context(), raw)
	if application.HasUnsupportedClaudeThread(raw) {
		rejectResume(r.Context())
		s.writeJSON(w, 400, map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "invalid_request_error",
				"message": "Message threads are not supported. Send the full conversation without 'thread'.",
				"details": map[string]any{
					"error_code":  "thread_unsupported_request",
					"unsupported": []string{"thread"},
				},
			},
		})
		return
	}
	req, model, err := s.Service.ClaudeRequestFromObject(r.Context(), raw)
	if err != nil {
		rejectResume(r.Context())
		status, message, _ := domain.ClassifyPayload(err)
		s.writeCompatError(w, r, status, message, "")
		return
	}
	activateResume(r.Context())
	anti := parseAntiTruncationHeader(r)
	if streamRequested(raw) {
		s.serveModelStream(w, r, req, anti, model, false)
		return
	}
	s.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
		return s.Service.GenerateContent(ctx, req.Model, req, anti)
	}, func(resp map[string]any) any {
		return application.ClaudeResponseWithContext(r.Context(), resp, model, application.ExtractStopSequences(req)...)
	})
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeCompatError(w, r, 405, "Method not allowed", "")
		return
	}
	body, err := readBody(r)
	if err != nil {
		rejectResume(r.Context())
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeCompatError(w, r, 413, "Request body exceeds configured limit", "invalid_request_error")
			return
		}
		s.writeCompatError(w, r, 400, "Unable to read request body", "invalid_request_error")
		return
	}
	raw, err := application.ParseRawMap(body)
	if err != nil {
		rejectResume(r.Context())
		s.writeCompatError(w, r, 400, err.Error(), "invalid_request_error")
		return
	}
	if err := application.NormalizeGenerationShape(raw, application.ResponseShape); err != nil {
		rejectResume(r.Context())
		s.writeCompatError(w, r, http.StatusBadRequest, err.Error(), "")
		return
	}
	requestctx.RecordRequestedParameters(r.Context(), raw)
	req, model, err := s.Service.ResponsesRequestFromObject(r.Context(), raw)
	if err != nil {
		rejectResume(r.Context())
		status, message, _ := domain.ClassifyPayload(err)
		s.writeCompatError(w, r, status, message, "")
		return
	}
	activateResume(r.Context())
	r = r.WithContext(application.WithResponsesOptions(r.Context(), application.BuildResponsesOptions(raw, req)))
	anti := parseAntiTruncationHeader(r)
	if streamRequested(raw) {
		s.serveModelStream(w, r, req, anti, model, false)
		return
	}
	s.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
		return s.Service.GenerateContent(ctx, req.Model, req, anti)
	}, func(resp map[string]any) any {
		return application.ResponsesResponseWithContext(r.Context(), resp, model)
	})
}

// Accumulate the character classes of Python's json.dumps(ensure_ascii=False)
// representation without allocating a second serialized request. Count the
// standard separators and string escapes, then apply one rounding step.
type claudeCount struct{ ascii, cjk, other int64 }

func (c *claudeCount) quoted(s string) {
	c.ascii += 2 // quotes
	for _, r := range s {
		switch {
		case r == '"' || r == '\\' || r == '\b' || r == '\t' || r == '\n' || r == '\f' || r == '\r':
			c.ascii += 2
		case r < 0x20:
			c.ascii += 6
		case r < 0x80:
			c.ascii++
		case r >= 0x3040 && r <= 0x30ff || r >= 0x3400 && r <= 0x4dbf || r >= 0x4e00 && r <= 0x9fff || r >= 0xac00 && r <= 0xd7af || r >= 0xf900 && r <= 0xfaff:
			c.cjk++
		default:
			c.other++
		}
	}
}

func (c *claudeCount) value(v any) {
	switch x := v.(type) {
	case []any:
		c.ascii += 2 + int64(2*max(0, len(x)-1)) // brackets plus ", "
		for _, item := range x {
			c.value(item)
		}
	case map[string]any:
		c.ascii += 2 + int64(2*max(0, len(x)-1)+2*len(x)) // braces, ", " and ": "
		for k, v := range x {
			c.quoted(k)
			c.value(v)
		}
	case string:
		c.quoted(x)
	case json.Number:
		repr := x.String()
		if strings.ContainsAny(repr, "eE.") {
			if f, err := x.Float64(); err == nil {
				repr = strconv.FormatFloat(f, 'g', -1, 64)
				if abs := math.Abs(f); (abs >= 1e-4 && abs < 1e16) || abs == 0 {
					repr = strconv.FormatFloat(f, 'f', -1, 64)
					if !strings.Contains(repr, ".") {
						repr += ".0"
					}
				}
			}
		} else if repr == "-0" {
			repr = "0"
		}
		c.ascii += int64(len(repr))
	case bool:
		if x {
			c.ascii += 4
		} else {
			c.ascii += 5
		}
	default:
		c.ascii += 4 // null
	}
}

// Match just a complete encoded image/PDF source in a message block, not
// plain text, arbitrary JSON, or a tool schema that happens to say "base64".
var claudeDataHeader = regexp.MustCompile(`(?i)^data:([\pL\pN_.+\-]+/[\pL\pN_.+\-]+)?(?:;[\pL\pN_.=\-]+|;"[^"]*")*;base64$`)

func countClaudeMediaBlock(c *claudeCount, raw any) {
	m, _ := raw.(map[string]any)
	if m["type"] != "document" && m["type"] != "image" {
		c.value(raw)
		return
	}
	src, _ := m["source"].(map[string]any)
	key := "data"
	mime, _ := src["media_type"].(string)
	value, _ := src[key].(string)
	payload := value
	switch src["type"] {
	case "base64":
		if _, present := src["media_type"]; !present {
			if m["type"] == "image" {
				mime = "image/png"
			} else {
				mime = "application/pdf"
			}
		}
	case "url":
		key = "url"
		value, _ = src[key].(string)
		s := strings.TrimSpace(value)
		header, data, ok := strings.Cut(s, ",")
		if !ok || !claudeDataHeader.MatchString(header) {
			c.value(raw)
			return
		}
		mime, _, _ = strings.Cut(header[len("data:"):], ";")
		payload = data
	default:
		c.value(raw)
		return
	}
	if len(value) <= 256 || (m["type"] == "image" && !strings.HasPrefix(strings.ToLower(mime), "image/")) || (m["type"] == "document" && !strings.EqualFold(mime, "application/pdf")) || !claudeBase64Chars(payload) {
		c.value(raw)
		return
	}
	size := len(value)
	if key == "url" {
		size = utf8.RuneCountInString(value)
		if size <= 256 {
			c.value(raw)
			return
		}
	}
	projectedSrc := maps.Clone(src)
	projectedSrc[key] = fmt.Sprintf("<base64 media: %d chars>", size)
	projectedBlock := maps.Clone(m)
	projectedBlock["source"] = projectedSrc
	c.value(projectedBlock)
}

func claudeBase64Chars(s string) bool {
	end := strings.TrimRight(s, "=")
	if len(end) == 0 || len(s)-len(end) > 2 {
		return false
	}
	for i := 0; i < len(end); i++ {
		b := end[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '/' || b == '+') {
			return false
		}
	}
	return true
}

func (c *claudeCount) blocks(v any, toolResults bool) {
	blocks, ok := v.([]any)
	if !ok {
		c.value(v)
		return
	}
	c.ascii += 2 + int64(2*max(0, len(blocks)-1))
	for _, item := range blocks {
		m, _ := item.(map[string]any)
		if toolResults && m["type"] == "tool_result" {
			if _, ok := m["content"].([]any); ok {
				c.ascii += 2 + int64(2*max(0, len(m)-1)+2*len(m))
				for k, v := range m {
					c.quoted(k)
					if k == "content" {
						c.blocks(v, false)
					} else {
						c.value(v)
					}
				}
				continue
			}
		}
		countClaudeMediaBlock(c, item)
	}
}

func estimateClaudeRequest(raw map[string]any, messages []any) int {
	var c claudeCount
	c.ascii = int64(len(`{"system": , "tools": , "messages": []}`) + 2*max(0, len(messages)-1))
	c.value(raw["system"])
	c.value(raw["tools"])
	for _, item := range messages {
		m, _ := item.(map[string]any)
		c.ascii += int64(len(`{"role": , "content": }`))
		c.value(m["role"])
		c.blocks(m["content"], true)
	}
	return max(1, int(float64(c.ascii)/3.5+float64(c.cjk)+float64(c.other)/1.5+0.5))
}

func (s *Server) handleClaudeCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeCompatError(w, r, 405, "Method not allowed", "")
		return
	}
	body, err := readBody(r)
	if err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeCompatError(w, r, 413, "Request body exceeds configured limit", "invalid_request_error")
			return
		}
		s.writeCompatError(w, r, 400, "Unable to read request body", "invalid_request_error")
		return
	}
	raw, err := application.ParseRawMap(body)
	if err != nil {
		s.writeCompatError(w, r, 400, err.Error(), "invalid_request_error")
		return
	}
	if err := application.NormalizeClaudeCountShape(raw); err != nil {
		s.writeCompatError(w, r, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	msgs, _ := raw["messages"].([]any)
	s.writeJSON(w, 200, map[string]any{"input_tokens": estimateClaudeRequest(raw, msgs)})
}

func (s *Server) handleCompatModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeCompatError(w, r, 405, "Method not allowed", "")
		return
	}
	models := s.listModelsWithVariants()
	if isClaudeRequest(r) {
		data := make([]any, 0, len(models))
		for _, m := range models {
			id := strings.TrimPrefix(stringValue(m["name"]), "models/")
			data = append(data, map[string]any{"type": "model", "id": id, "display_name": m["displayName"], "created_at": "2025-01-01T00:00:00Z"})
		}
		var first, last any
		if len(data) > 0 {
			first = stringValue(pickMapAt(data, 0)["id"])
			last = stringValue(pickMapAt(data, len(data)-1)["id"])
		}
		s.writeJSON(w, 200, map[string]any{"data": data, "first_id": first, "has_more": false, "last_id": last})
		return
	}
	data := make([]any, 0, len(models))
	for _, m := range models {
		data = append(data, map[string]any{
			"id":     strings.TrimPrefix(stringValue(m["name"]), "models/"),
			"object": "model", "created": 1735689600, "owned_by": "google",
		})
	}
	s.writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

func pickMapAt(list []any, idx int) map[string]any {
	if idx < 0 || idx >= len(list) {
		return map[string]any{}
	}
	m, _ := list[idx].(map[string]any)
	return m
}

func (s *Server) handleCompatModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeCompatError(w, r, 405, "Method not allowed", "")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	model, ok := s.getModelWithVariants(id)
	if !ok {
		s.writeCompatError(w, r, 404, "model not found", "not_found_error")
		return
	}
	if clean := strings.TrimPrefix(stringValue(model["name"]), "models/"); clean != "" {
		id = clean
	}
	if isClaudeRequest(r) {
		s.writeJSON(w, 200, map[string]any{
			"type": "model", "id": id, "display_name": model["displayName"], "created_at": "2025-01-01T00:00:00Z",
		})
		return
	}
	s.writeJSON(w, 200, map[string]any{
		"id": id, "object": "model", "created": 1735689600, "owned_by": "google",
	})
}
