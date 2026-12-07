package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"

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
	v, _ := raw["stream"].(bool)
	return v
}

func (s *Server) handleOpenAIChat(w http.ResponseWriter, r *http.Request) {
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
	requestctx.RecordRequestedParameters(r.Context(), raw)
	req, model, err := s.Service.OpenAIRequestFromObject(r.Context(), raw)
	if err != nil {
		status, message, _ := domain.ClassifyPayload(err)
		s.writeCompatError(w, r, status, message, "")
		return
	}
	includeUsage := false
	if opts, ok := raw["stream_options"].(map[string]any); ok {
		includeUsage, _ = opts["include_usage"].(bool)
	}
	anti := parseAntiTruncationHeader(r)
	if streamRequested(raw) {
		s.serveModelStream(w, r, req, anti, model, includeUsage)
		return
	}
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
	requestctx.RecordRequestedParameters(r.Context(), raw)
	req, model, err := s.Service.ClaudeRequestFromObject(r.Context(), raw)
	if err != nil {
		status, message, _ := domain.ClassifyPayload(err)
		s.writeCompatError(w, r, status, message, "")
		return
	}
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
	requestctx.RecordRequestedParameters(r.Context(), raw)
	req, model, err := s.Service.ResponsesRequestFromObject(r.Context(), raw)
	if err != nil {
		status, message, _ := domain.ClassifyPayload(err)
		s.writeCompatError(w, r, status, message, "")
		return
	}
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

func estimateStringTokens(text string) float64 {
	var total float64
	for _, r := range text {
		switch {
		case r < 0x80:
			total += 1.0 / 3.5
		case (r >= 0x3000 && r <= 0x9FFF) || (r >= 0xAC00 && r <= 0xD7AF) ||
			(r >= 0xF900 && r <= 0xFAFF) || (r >= 0x20000 && r <= 0x2FA1F):
			total += 1.0
		default:
			total += 1.0 / 1.5
		}
	}
	return total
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
	msgs, ok := raw["messages"].([]any)
	if !ok || len(msgs) == 0 {
		s.writeCompatError(w, r, 400, "messages is required", "invalid_request_error")
		return
	}
	var total float64
	var count func(v any)
	count = func(v any) {
		switch x := v.(type) {
		case string:
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(x)), "data:") {
				total += 1024
				return
			}
			total += estimateStringTokens(x)
		case []any:
			for _, item := range x {
				count(item)
			}
		case map[string]any:
			if stringValue(x["type"]) == "base64" {
				if _, hasData := x["data"].(string); hasData {
					total += 1024
					return
				}
			}
			for _, val := range x {
				count(val)
			}
		}
	}
	count(raw["system"])
	count(raw["tools"])
	count(msgs)
	tokens := int(math.Ceil(total))
	if tokens < 1 {
		tokens = 1
	}
	s.writeJSON(w, 200, map[string]any{"input_tokens": tokens})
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
		first, last := "", ""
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
