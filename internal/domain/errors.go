// Package domain contains shared error types and response models.
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Kind classifies an upstream failure.
type Kind int

const (
	KindUnknown Kind = iota
	KindAuth
	KindSessionExpired
	KindVerificationRequired
	KindUsageLimit
	KindRequest
	KindTransport
	KindMemory
	KindSize
)

// Error is the canonical domain error.
type Error struct {
	Kind    Kind
	Status  int
	Message string
	GRPC    int
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

func NewError(kind Kind, status int, message string) *Error {
	return &Error{Kind: kind, Status: status, Message: message}
}

func AuthErrorf(format string, args ...any) *Error {
	return &Error{Kind: KindAuth, Status: 403, Message: fmt.Sprintf(format, args...)}
}

func SessionExpiredf(format string, args ...any) *Error {
	return &Error{Kind: KindSessionExpired, Status: 401, Message: fmt.Sprintf(format, args...)}
}

func VerificationRequiredf(format string, args ...any) *Error {
	return &Error{Kind: KindVerificationRequired, Status: 403, Message: fmt.Sprintf(format, args...)}
}

func UsageLimitf(format string, args ...any) *Error {
	return &Error{Kind: KindUsageLimit, Status: 429, Message: fmt.Sprintf(format, args...)}
}

func RequestError(status int, message string) *Error {
	return &Error{Kind: KindRequest, Status: status, Message: message}
}

func TransportErrorf(format string, args ...any) *Error {
	return &Error{Kind: KindTransport, Status: 502, Message: fmt.Sprintf(format, args...)}
}

func MemoryLimitError() *Error {
	return &Error{Kind: KindMemory, Status: 503, Message: "Gateway in-flight memory budget exhausted"}
}

func SizeLimitError() *Error {
	return &Error{Kind: KindSize, Status: 502, Message: "Upstream response exceeds the configured size limit"}
}

type httpStatusError interface {
	HTTPStatus() int
}

// AsError converts any error into a *Error, preserving wrapped domain errors.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) && e != nil {
		return e
	}
	var hse httpStatusError
	if errors.As(err, &hse) && hse != nil {
		status := hse.HTTPStatus()
		if status >= 400 && status < 600 {
			return RequestError(status, err.Error())
		}
	}
	return &Error{Kind: KindUnknown, Status: 500, Message: err.Error()}
}

var grpcCodeToHTTP = map[int]int{
	1: 499, 2: 500, 3: 400, 4: 504, 5: 404, 6: 409, 7: 403, 8: 429,
	9: 400, 10: 409, 11: 400, 12: 501, 13: 500, 14: 503, 15: 500, 16: 401,
}

// ParseUpstreamGRPCError parses JSPB/JSON errors into (code, message).
func ParseUpstreamGRPCError(raw string) (int, bool, string) {
	if strings.TrimSpace(raw) == "" {
		return 0, false, ""
	}
	text := strings.TrimSpace(raw)
	text = strings.TrimPrefix(text, ")]}'")
	text = strings.TrimLeft(text, " \t\r\n")
	if strings.HasPrefix(text, "[,") {
		text = "[null," + text[2:]
	}
	var root any
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return 0, false, text
	}
	pending := []any{root}
	for len(pending) > 0 {
		obj := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		switch v := obj.(type) {
		case []any:
			if len(v) >= 2 {
				code, cOK := numberInt(v[0])
				msg, mOK := v[1].(string)
				if cOK && mOK && msg != "" {
					return code, true, msg
				}
			}
			for i := len(v) - 1; i >= 0; i-- {
				pending = append(pending, v[i])
			}
		case map[string]any:
			if errObj, ok := v["error"].(map[string]any); ok {
				if msg, ok := errObj["message"].(string); ok {
					code := 0
					found := false
					switch c := errObj["code"].(type) {
					case json.Number:
						if n, err := c.Int64(); err == nil {
							code, found = int(n), true
						}
					case float64:
						code, found = int(c), true
					}
					if found {
						return code, true, msg
					}
					return 0, false, msg
				}
			}
		}
	}
	return 0, false, text
}

func numberInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case bool:
		return 0, false
	}
	return 0, false
}

// IsHTMLPayload detects HTML responses.
func IsHTMLPayload(text, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml") {
		return true
	}
	head := strings.TrimLeft(text, " \t\r\n")
	head = strings.ToLower(head[:min(len(head), 120)])
	return strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html")
}

// IsLoginRedirectPayload detects HTML/plain-text login redirects while never
// misclassifying valid JSON/JSPB API responses that happen to discuss login URLs.
func IsLoginRedirectPayload(text string) bool {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	if trimmed == "" || strings.HasPrefix(trimmed, ")]}'") || strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
		return false
	}
	sample := trimmed
	if len(sample) > 65536 {
		sample = sample[:65536]
	}
	lower := strings.ToLower(sample)
	return strings.Contains(lower, "servicelogin") ||
		strings.Contains(lower, "accounts.google.com/v3/signin") ||
		strings.Contains(lower, "aistudio.google.com/welcome")
}

// IsVerificationRequiredMessage detects the verification gate message.
func IsVerificationRequiredMessage(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	return strings.Contains(lower, "aistudio.google.com/verify-account") ||
		strings.Contains(lower, "gemini-api/docs/verification") ||
		strings.Contains(lower, "account must be verified") ||
		(strings.Contains(lower, "verify your account") && strings.Contains(lower, "gemini"))
}

// IsPermanentForbiddenMessage detects non-WAA 403 errors (region restriction,
// account suspension, model entitlement) that should not trip the WAA circuit
// breaker or retry proof minting on the same account.
func IsPermanentForbiddenMessage(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	return strings.Contains(lower, "user location is not supported") ||
		strings.Contains(lower, "not available in your country") ||
		strings.Contains(lower, "account has been suspended") ||
		strings.Contains(lower, "account is disabled") ||
		strings.Contains(lower, "terms of service")
}

// IsVerificationRequired reports whether err is a verification error.
func IsVerificationRequired(err error) bool {
	e := AsError(err)
	return e != nil && (e.Kind == KindVerificationRequired ||
		(e.Kind == KindAuth && IsVerificationRequiredMessage(e.Message)))
}

// ClassifyError classifies an upstream HTTP failure.
func ClassifyError(status int, body, contentType string) *Error {
	if IsLoginRedirectPayload(body) {
		return SessionExpiredf("登录态已失效: 被重定向至 Google 登录页")
	}
	grpc, ok, msg := ParseUpstreamGRPCError(body)
	return classifyParsedError(status, body, contentType, grpc, ok, msg)
}

// ClassifyGenerationHTMLError returns a RequestError for actual HTTP HTML errors.
func ClassifyGenerationHTMLError(status int, body string) *Error {
	return ClassifyGenerationHTMLErrorWithContentType(status, body, "")
}

// ClassifyGenerationHTMLErrorWithContentType returns a RequestError for HTTP HTML error pages.
func ClassifyGenerationHTMLErrorWithContentType(status int, body, contentType string) *Error {
	if status >= 400 && status <= 599 && status != 401 && status != 403 && status != 429 && IsHTMLPayload(body, contentType) {
		return RequestError(status, "上游返回 HTML 错误页")
	}
	return nil
}

// ClassifyGenerationError classifies a generation response.
func ClassifyGenerationError(status int, body string) *Error {
	return ClassifyGenerationErrorWithContentType(status, body, "")
}

// ClassifyGenerationErrorWithContentType classifies a generation response using Content-Type too.
func ClassifyGenerationErrorWithContentType(status int, body, contentType string) *Error {
	if page := ClassifyGenerationHTMLErrorWithContentType(status, body, contentType); page != nil && !IsLoginRedirectPayload(body) {
		return page
	}
	return ClassifyError(status, body, contentType)
}

// ClassifyStandaloneError detects a complete error inside a 200 response.
func ClassifyStandaloneError(body string) *Error {
	text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body), ")]}'"))
	if rest, array := strings.CutPrefix(text, "["); array {
		// Standalone array errors start with null (sometimes omitted).
		// Don't decode a normal nested response a second time just to rule it out.
		if strings.HasPrefix(rest, ",") {
			text = "[null" + rest
		} else if !strings.HasPrefix(strings.TrimLeft(rest, " \t\r\n"), "null") {
			return nil
		}
	} else if !strings.HasPrefix(text, "{") {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil
	}
	var code any
	var msg any
	switch v := root.(type) {
	case map[string]any:
		if len(v) != 1 {
			return nil
		}
		errObj, ok := v["error"].(map[string]any)
		if !ok {
			return nil
		}
		code, msg = errObj["code"], errObj["message"]
	case []any:
		if len(v) != 2 || v[0] != nil {
			return nil
		}
		pair, ok := v[1].([]any)
		if !ok || len(pair) < 2 {
			return nil
		}
		code, msg = pair[0], pair[1]
	default:
		return nil
	}
	codeNum, ok := numberInt(code)
	msgStr, ok2 := msg.(string)
	if ok && ok2 && msgStr != "" && (codeNum >= 400 && codeNum <= 599 || (grpcCodeToHTTP[codeNum] != 0 && codeNum != 2)) {
		return classifyParsedError(200, body, "", codeNum, true, msgStr)
	}
	return nil
}

func classifyParsedError(status int, body, contentType string, grpc int, hasGRPC bool, msg string) *Error {
	clean := msg
	if clean == "" {
		if len(body) > 200 {
			clean = body[:200]
		} else {
			clean = body
		}
	}
	withGRPC := func(e *Error) *Error {
		if hasGRPC {
			e.GRPC = grpc
		}
		return e
	}
	if (hasGRPC && (grpc == 8 || grpc == 429)) || status == 429 {
		return withGRPC(UsageLimitf("配额耗尽: %s", clean))
	}
	if (hasGRPC && (grpc == 16 || grpc == 401)) || status == 401 {
		return withGRPC(SessionExpiredf("认证失效 (HTTP 401): %s", clean))
	}
	if (hasGRPC && (grpc == 7 || grpc == 403)) || status == 403 {
		if IsVerificationRequiredMessage(clean) {
			return withGRPC(VerificationRequiredf("账号待验证 (HTTP 403): %s", clean))
		}
		return withGRPC(AuthErrorf("权限被拒绝 (HTTP 403): %s", clean))
	}
	if IsHTMLPayload(body, contentType) {
		return withGRPC(TransportErrorf("上游返回 HTML 错误页 (HTTP %d)", status))
	}
	effective := status
	if hasGRPC {
		if mapped, ok := grpcCodeToHTTP[grpc]; ok {
			effective = mapped
		} else if grpc >= 400 && grpc <= 599 {
			effective = grpc
		}
	}
	return withGRPC(RequestError(effective, clean))
}

// IsTransientRPCError detects the ambiguous 404 routing error.
func IsTransientRPCError(err error) bool {
	e := AsError(err)
	if e == nil || e.Kind != KindRequest || e.Status != 404 {
		return false
	}
	lower := strings.ToLower(e.Message)
	return strings.Contains(lower, "ambiguous request for service") && strings.Contains(lower, "generatecontent")
}

// IsCorruptedThoughtSignature detects the corrupted thought signature error.
func IsCorruptedThoughtSignature(err error) bool {
	e := AsError(err)
	if e == nil || e.Kind != KindRequest || e.Status != 400 {
		return false
	}
	_, _, msg := ParseUpstreamGRPCError(e.Message)
	return strings.EqualFold(strings.TrimRight(strings.TrimSpace(msg), "."), "corrupted thought signature")
}

// IsTransportError reports whether err is a transport-style failure.
func IsTransportError(err error) bool {
	e := AsError(err)
	if e == nil {
		return false
	}
	if e.Kind == KindTransport {
		return true
	}
	if e.Kind == KindUnknown {
		lower := strings.ToLower(e.Message)
		for _, k := range []string{"timeout", "closed", "aborted", "snapshot", "connection"} {
			if strings.Contains(lower, k) {
				return true
			}
		}
	}
	return false
}

// IsRetryableUpstreamError reports whether a retry is safe.
func IsRetryableUpstreamError(err error) bool {
	e := AsError(err)
	if e == nil {
		return false
	}
	if e.Kind == KindMemory || e.Kind == KindSize {
		return false
	}
	return IsTransportError(err) || (e.Kind == KindRequest && (e.Status == 502 || e.Status == 503 || e.Status == 504))
}

// OpenAIErrorType is shared by HTTP errors and Responses failure details.
func OpenAIErrorType(status int) string {
	switch status {
	case 400, 413:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 429:
		return "rate_limit_error"
	case 500:
		return "internal_error"
	default:
		return "api_error"
	}
}

// GeminiStatus maps HTTP status to a Gemini status string.
func GeminiStatus(status int) string {
	switch status {
	case 400:
		return "INVALID_ARGUMENT"
	case 401:
		return "UNAUTHENTICATED"
	case 403:
		return "PERMISSION_DENIED"
	case 404:
		return "NOT_FOUND"
	case 429:
		return "RESOURCE_EXHAUSTED"
	case 500:
		return "INTERNAL"
	case 502, 503:
		return "UNAVAILABLE"
	case 504:
		return "DEADLINE_EXCEEDED"
	default:
		if status >= 500 {
			return "INTERNAL"
		}
		return "UNKNOWN"
	}
}

// ClassifyPayload returns (status, message, geminiStatus) for API serialization.
func ClassifyPayload(err error) (int, string, string) {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 504, "Request exceeded total timeout", "DEADLINE_EXCEEDED"
		}
		if errors.Is(err, context.Canceled) {
			return 499, "Request canceled", "CANCELLED"
		}
	}
	e := AsError(err)
	if e == nil {
		return 500, "Internal server error", "INTERNAL"
	}
	if e.Kind == KindUnknown || e.Kind == KindTransport {
		lower := strings.ToLower(e.Message)
		if strings.Contains(lower, "context deadline exceeded") || strings.Contains(lower, "total timeout") {
			return 504, "Request exceeded total timeout", "DEADLINE_EXCEEDED"
		}
		if strings.Contains(lower, "context canceled") {
			return 499, "Request canceled", "CANCELLED"
		}
	}
	switch e.Kind {
	case KindSessionExpired:
		return 401, "All accounts have expired sessions. Please import fresh cookies.", "UNAUTHENTICATED"
	case KindVerificationRequired:
		return 403, e.Message, "PERMISSION_DENIED"
	case KindAuth:
		return 403, e.Message, "PERMISSION_DENIED"
	case KindUsageLimit:
		return 429, e.Message, "RESOURCE_EXHAUSTED"
	case KindMemory:
		return 503, e.Message, "UNAVAILABLE"
	case KindSize:
		return 502, e.Message, "UNAVAILABLE"
	case KindRequest:
		status := e.Status
		if status == 0 {
			status = 500
		}
		if status == 204 {
			status = 502
		}
		return status, e.Message, GeminiStatus(status)
	case KindTransport:
		return 502, e.Message, "UNAVAILABLE"
	default:
		return 500, e.Message, "INTERNAL"
	}
}
