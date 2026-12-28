// Package domain contains shared error types and response models.
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Kind classifies an upstream failure.
type Kind int

const (
	KindUnknown Kind = iota
	KindAuth
	KindSessionExpired
	KindVerificationRequired
	KindRegionRestricted
	KindAccountRestricted
	KindModelUnavailable
	KindUsageLimit
	KindRequest
	KindTransport
	KindMemory
	KindSize
)

// Error is the canonical domain error.
type Error struct {
	Kind      Kind
	Status    int
	Message   string
	GRPC      int
	QuotaInfo *QuotaErrorInfo
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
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

func RegionRestrictedf(format string, args ...any) *Error {
	return &Error{Kind: KindRegionRestricted, Status: 403, Message: fmt.Sprintf(format, args...)}
}

func AccountRestrictedf(format string, args ...any) *Error {
	return &Error{Kind: KindAccountRestricted, Status: 403, Message: fmt.Sprintf(format, args...)}
}

func ModelUnavailablef(status int, format string, args ...any) *Error {
	if status == 0 {
		status = 403
	}
	return &Error{Kind: KindModelUnavailable, Status: status, Message: fmt.Sprintf(format, args...)}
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
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, false, ""
	}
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
				code, cOK := jsonErrorCode(v[0])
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
					code, found := jsonErrorCode(errObj["code"])
					return code, found, msg
				}
			}
		}
	}
	return 0, false, text
}

// Both error decoders use UseNumber. Invalid codes must not leak a
// saturated value on overflow, even when the object still supplies a message.
func jsonErrorCode(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil {
		return 0, false
	}
	return int(i), true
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

// ClassifyGenerationHTMLErrorWithContentType returns a RequestError for HTTP HTML error pages.
func ClassifyGenerationHTMLErrorWithContentType(status int, body, contentType string) *Error {
	if status >= 400 && status <= 599 && status != 401 && status != 403 && status != 429 && IsHTMLPayload(body, contentType) {
		return RequestError(status, "上游返回 HTML 错误页")
	}
	return nil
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
	codeNum, ok := jsonErrorCode(code)
	msgStr, ok2 := msg.(string)
	if ok && ok2 && msgStr != "" && (codeNum >= 400 && codeNum <= 599 || (grpcCodeToHTTP[codeNum] != 0 && codeNum != 2)) {
		return classifyParsedError(200, body, "", codeNum, true, msgStr)
	}
	return nil
}

// IsCaptchaChallengeMessage detects reCAPTCHA / human-verification challenges.
func IsCaptchaChallengeMessage(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	return strings.Contains(lower, "recaptcha") ||
		strings.Contains(lower, "captcha") ||
		strings.Contains(lower, "unusual traffic") ||
		strings.Contains(lower, "/sorry/index") ||
		strings.Contains(lower, "google.com/sorry") ||
		strings.Contains(lower, "challenge_required") ||
		strings.Contains(lower, "verify you are human") ||
		strings.Contains(text, "验证您是真人") ||
		strings.Contains(text, "验证您是人类") ||
		strings.Contains(text, "扫描此二维码") ||
		strings.Contains(text, "人机验证") ||
		strings.Contains(text, "异常流量")
}

// IsRegionRestrictedMessage detects proxy-exit region blocks that are unrelated
// to the account itself.
func IsRegionRestrictedMessage(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	return strings.Contains(lower, "user location is not supported") ||
		strings.Contains(lower, "available-regions") ||
		strings.Contains(lower, "not available in your country") ||
		strings.Contains(lower, "not available in your region") ||
		strings.Contains(lower, "region is not supported") ||
		strings.Contains(lower, "country/region") ||
		strings.Contains(text, "不支持当前出口地区") ||
		strings.Contains(text, "当前出口节点地区不受")
}

// IsAccountRestrictedMessage detects account-level AI Studio service restrictions.
func IsAccountRestrictedMessage(text string) bool {
	if text == "" || IsRegionRestrictedMessage(text) {
		return false
	}
	lower := strings.ToLower(text)
	return strings.Contains(lower, "servicerestricted") ||
		strings.Contains(lower, "myaccount.google.com/restrictions") ||
		strings.Contains(lower, "account is restricted") ||
		strings.Contains(lower, "account has been suspended") ||
		strings.Contains(lower, "account is suspended")
}

// IsQuotaCounting503Message detects high-demand 503 responses that consume quota
// and should not be blindly retried.
func IsQuotaCounting503Message(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	return strings.Contains(lower, "this model is currently experiencing high demand") ||
		strings.Contains(lower, "spikes in demand are usually temporary") ||
		strings.Contains(lower, "the model is overloaded")
}

// IsQuotaCounting503 reports whether err is a quota-counting high-demand 503 error.
func IsQuotaCounting503(err error) bool {
	e := AsError(err)
	return e != nil && e.Kind == KindRequest && e.Status == 503 && IsQuotaCounting503Message(e.Message)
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
		e := withGRPC(UsageLimitf("配额耗尽: %s", clean))
		e.QuotaInfo = ParseQuotaError(body, clean)
		return e
	}
	if (hasGRPC && (grpc == 16 || grpc == 401)) || status == 401 {
		return withGRPC(SessionExpiredf("认证失效 (HTTP 401): %s", clean))
	}
	if (hasGRPC && (grpc == 7 || grpc == 403)) || status == 403 {
		if IsVerificationRequiredMessage(clean) || IsCaptchaChallengeMessage(clean) {
			return withGRPC(VerificationRequiredf("账号待验证 (HTTP 403): %s", clean))
		}
		if IsRegionRestrictedMessage(clean) {
			return withGRPC(RegionRestrictedf("出口地区不支持 (HTTP 403): %s", clean))
		}
		if IsAccountRestrictedMessage(clean) {
			return withGRPC(AccountRestrictedf("账号服务受限 (HTTP 403): %s", clean))
		}
		if IsModelUnavailableMessage(clean) || IsModelUnavailableMessage(body) {
			return withGRPC(ModelUnavailablef(403, "当前账号无权使用该模型 (HTTP 403): %s", clean))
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
	if effective != 400 && IsCaptchaChallengeMessage(clean) {
		return withGRPC(VerificationRequiredf("账号待验证 (HTTP %d): %s", effective, clean))
	}
	if effective != 400 && (IsModelUnavailableMessage(clean) || IsModelUnavailableMessage(body)) {
		return withGRPC(ModelUnavailablef(effective, "当前账号无权使用该模型 (HTTP %d): %s", effective, clean))
	}
	return withGRPC(RequestError(effective, clean))
}

var zeroQuotaLimitRE = regexp.MustCompile(`(?i)\b(?:quota\s+limit\s+(?:is|=)|limit\s*(?:of|:|is|=)|free_tier_requests[^\n.]{0,40}limit\s*:)\s*0([^\d.]|\.[^0-9]|$)`)

// IsModelUnavailableMessage detects entitlement/permission rejections for a specific model
// on the current account (never matching region blocks, verification, or generic WAA 403s).
func IsModelUnavailableMessage(text string) bool {
	if text == "" || IsRegionRestrictedMessage(text) || IsVerificationRequiredMessage(text) || IsAccountRestrictedMessage(text) {
		return false
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "ambiguous request for service") {
		return false
	}
	hints := []string{
		"not available for your",
		"not available on your",
		"unavailable for your",
		"does not have access to this model",
		"do not have access to this model",
		"no access to this model",
		"no access to model",
		"model is not available for",
		"model is not supported for your",
		"model is not enabled for your",
		"not eligible for this model",
		"not entitled to access",
		"not entitled to use",
		"requires a paid",
		"requires google ai pro",
		"requires google ai ultra",
		"requires a google ai",
		"requires subscription",
		"paid subscription required",
		"paid plan required",
		"upgrade to google ai",
		"upgrade your plan",
		"restricted to paid",
		"not available for trial",
		"trial accounts cannot",
		"access to this model is restricted",
	}
	for _, h := range hints {
		if strings.Contains(lower, h) {
			return true
		}
	}
	return false
}

// IsZeroQuotaLimitError reports whether a 429 error explicitly indicates limit=0 for this model.
func IsZeroQuotaLimitError(err error) bool {
	e := AsError(err)
	if e == nil || e.Kind != KindUsageLimit {
		return false
	}
	if e.QuotaInfo != nil {
		if e.QuotaInfo.Unit == "zero" {
			return true
		}
		if e.QuotaInfo.Limit != nil && *e.QuotaInfo.Limit == 0 {
			return true
		}
		if zeroQuotaLimitRE.MatchString(e.QuotaInfo.RawMessage) {
			return true
		}
	}
	return zeroQuotaLimitRE.MatchString(e.Message)
}

// IsThinkingLevelRejectedError reports whether an HTTP 400 error indicates the requested
// thinking level is unsupported or invalid for the target model.
func IsThinkingLevelRejectedError(err error) bool {
	e := AsError(err)
	if e == nil || e.Kind != KindRequest || e.Status != 400 {
		return false
	}
	lower := strings.ToLower(e.Message)
	if !strings.Contains(lower, "thinking") {
		return false
	}
	if !strings.Contains(lower, "level") && !strings.Contains(lower, "thinkingconfig") && !strings.Contains(lower, "thinking_config") && !strings.Contains(lower, "minimal") && !strings.Contains(lower, "xhigh") && !strings.Contains(lower, "extra_high") {
		return false
	}
	return strings.Contains(lower, "invalid") ||
		strings.Contains(lower, "not supported") ||
		strings.Contains(lower, "unsupported") ||
		strings.Contains(lower, "unknown") ||
		strings.Contains(lower, "not allowed") ||
		strings.Contains(lower, "enum")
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
	if e.Kind == KindMemory || e.Kind == KindSize || IsQuotaCounting503(e) {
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
	case KindRegionRestricted:
		return 403, e.Message, "PERMISSION_DENIED"
	case KindAccountRestricted:
		return 403, e.Message, "PERMISSION_DENIED"
	case KindModelUnavailable:
		status := e.Status
		if status == 0 {
			status = 403
		}
		return status, e.Message, "PERMISSION_DENIED"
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
