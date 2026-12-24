package domain

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// QuotaErrorInfo holds structured quota and retry-delay metadata parsed from
// an upstream HTTP 429 / RESOURCE_EXHAUSTED response.
type QuotaErrorInfo struct {
	Metric            string   `json:"metric,omitempty"`
	Limit             *int     `json:"limit,omitempty"`
	Model             string   `json:"model,omitempty"`
	Description       string   `json:"description,omitempty"`
	RetryAfterSeconds *float64 `json:"retry_after_seconds,omitempty"`
	Unit              string   `json:"unit,omitempty"`      // "minute" | "day" | "zero" | "unknown"
	Dimension         string   `json:"dimension,omitempty"` // "token" | "request" | "unknown"
	IsDaily           bool     `json:"is_daily,omitempty"`
	IsGlobal          bool     `json:"is_global,omitempty"`
	RawMessage        string   `json:"raw_message,omitempty"`
}

// BadgeLabel returns a compact UI badge label (TPD / TPM / RPD / RPM / 429).
func (q *QuotaErrorInfo) BadgeLabel() string {
	if q == nil {
		return "429"
	}
	if q.Unit == "zero" {
		return "无额度"
	}
	switch q.Dimension {
	case "token":
		if q.Unit == "day" || q.IsDaily {
			return "TPD"
		}
		if q.Unit == "minute" {
			return "TPM"
		}
		return "TOK"
	case "request":
		if q.Unit == "day" || q.IsDaily {
			return "RPD"
		}
		if q.Unit == "minute" {
			return "RPM"
		}
		return "REQ"
	}
	if q.Unit == "day" || q.IsDaily {
		return "日限"
	}
	if q.Unit == "minute" {
		return "分限"
	}
	return "429"
}

var (
	quotaMetricRe       = regexp.MustCompile(`(?i)Quota exceeded for metric:\s*([^\s,;]+)`)
	quotaLimitRe        = regexp.MustCompile(`(?i)\blimit:\s*(\d+)`)
	quotaModelRe        = regexp.MustCompile(`(?i)\bmodel:\s*([^\s,;]+)`)
	quotaDescRe         = regexp.MustCompile(`(?i)\bdescription:\s*(.+?)(?:\s*(?:See https?://|Please retry in|\n|$))`)
	quotaRetryInRe      = regexp.MustCompile(`(?i)Please retry in\s+([0-9]+(?:\.[0-9]+)?)\s*(ms|s|m|h)\b`)
	quotaNatDurationRe  = regexp.MustCompile(`(?i)(?:resets|retry|try again|available)\s+in\s+([^).;\n]+)`)
	quotaDurationCompRe = regexp.MustCompile(`(?i)([0-9]+(?:\.[0-9]+)?)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s|ms)\b`)
	quotaDurationStrRe  = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)\s*(ms|s|m|h)$`)
	quotaDayWordRe      = regexp.MustCompile(`(?i)\b(?:rpd|tpd)\b`)
	quotaMinuteWordRe   = regexp.MustCompile(`(?i)\b(?:rpm|tpm)\b`)
)

const (
	maxQuotaRetrySeconds = 48 * 3600.0
	maxQuotaWalkDepth    = 32
	maxQuotaMetricRunes  = 160
	maxQuotaDescRunes    = 240
	maxQuotaMsgRunes     = 300
)

func clampRetrySeconds(val float64) (float64, bool) {
	if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, false
	}
	if val > maxQuotaRetrySeconds {
		return maxQuotaRetrySeconds, true
	}
	return val, true
}

func truncateQuotaText(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes-1]) + "…"
}

const (
	jspbFieldViolationsContainer = 29
	jspbFieldResetTimestamp      = 33
	jspbFieldViolationSubject    = 1
	jspbFieldViolationDesc       = 2
	jspbFieldViolationMetric     = 4
	jspbFieldViolationPeriod     = 5
)

func parseDurationSeconds(value float64, unit string) float64 {
	u := strings.ToLower(unit)
	switch {
	case u == "ms":
		return value / 1000.0
	case strings.HasPrefix(u, "d"):
		return value * 86400.0
	case strings.HasPrefix(u, "h"):
		return value * 3600.0
	case strings.HasPrefix(u, "m"):
		return value * 60.0
	default:
		return value
	}
}

func parseNaturalDurationSeconds(text string) (float64, bool, bool) {
	for _, m := range quotaNatDurationRe.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		var total float64
		matched := false
		hasLong := false
		for _, cm := range quotaDurationCompRe.FindAllStringSubmatch(m[1], -1) {
			if len(cm) < 3 {
				continue
			}
			val, err := strconv.ParseFloat(cm[1], 64)
			if err != nil {
				continue
			}
			matched = true
			ul := strings.ToLower(cm[2])
			if strings.HasPrefix(ul, "d") || strings.HasPrefix(ul, "h") {
				hasLong = true
			}
			total += parseDurationSeconds(val, cm[2])
		}
		if matched && total > 0 {
			return total, hasLong, true
		}
	}
	return 0, false, false
}

func getJSPBField(data any, fieldNo int) any {
	switch v := data.(type) {
	case map[string]any:
		if val, ok := v[strconv.Itoa(fieldNo)]; ok {
			return val
		}
	case []any:
		if len(v) == 0 {
			return nil
		}
		tail, hasSparseTail := v[len(v)-1].(map[string]any)
		posLen := len(v)
		if hasSparseTail {
			posLen--
		}
		idx := fieldNo - 1
		if idx >= 0 && idx < posLen && v[idx] != nil {
			return v[idx]
		}
		if hasSparseTail {
			if val, ok := tail[strconv.Itoa(fieldNo)]; ok {
				return val
			}
		}
	}
	return nil
}

func normalizeSparseJSPBText(raw string) string {
	text := strings.TrimSpace(raw)
	text = strings.TrimPrefix(text, ")]}'")
	text = strings.TrimLeft(text, " \t\r\n")
	if strings.HasPrefix(text, "[,") {
		text = "[null," + text[2:]
	}
	// Replace empty array slots like ",," or "[," with nulls where safe for JSON decoding.
	var out strings.Builder
	out.Grow(len(text) + 16)
	inString := false
	escaped := false
	prevNonSpace := byte(0)
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if inString {
			out.WriteByte(ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
				prevNonSpace = ch
			}
			continue
		}
		if ch == '"' {
			inString = true
			out.WriteByte(ch)
			prevNonSpace = ch
			continue
		}
		if ch == ',' && (prevNonSpace == '[' || prevNonSpace == ',') {
			out.WriteString("null,")
			prevNonSpace = ','
			continue
		}
		out.WriteByte(ch)
		if ch != ' ' && ch != '\t' && ch != '\r' && ch != '\n' {
			prevNonSpace = ch
		}
	}
	return out.String()
}

func extractGRPCQuotaDetails(rawResponse string) (*float64, map[string]string) {
	metadata := map[string]string{}
	if strings.TrimSpace(rawResponse) == "" {
		return nil, metadata
	}
	dec := json.NewDecoder(strings.NewReader(normalizeSparseJSPBText(rawResponse)))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, metadata
	}
	var retrySecs *float64
	setRetry := func(val float64) {
		if clamped, ok := clampRetrySeconds(val); ok {
			cp := clamped
			retrySecs = &cp
		}
	}
	var walk func(obj any, depth int)
	walk = func(obj any, depth int) {
		if depth > maxQuotaWalkDepth {
			return
		}
		switch v := obj.(type) {
		case []any:
			if len(v) >= 2 {
				if typeURL, ok := v[0].(string); ok {
					switch {
					case strings.Contains(typeURL, "RetryInfo"):
						var payload any = v
						if len(v) == 2 {
							switch inner := v[1].(type) {
							case []any, map[string]any:
								payload = inner
							}
						}
						switch p := payload.(type) {
						case []any:
							if len(p) > 0 {
								switch first := p[0].(type) {
								case json.Number:
									if secs, err := first.Float64(); err == nil {
										var nanos float64
										if len(p) > 1 {
											if n, ok := p[1].(json.Number); ok {
												if nf, err := n.Float64(); err == nil {
													nanos = nf
												}
											}
										}
										setRetry(secs + nanos/1e9)
									}
								case string:
									if m := quotaDurationStrRe.FindStringSubmatch(strings.TrimSpace(first)); len(m) == 3 {
										if val, err := strconv.ParseFloat(m[1], 64); err == nil {
											setRetry(parseDurationSeconds(val, m[2]))
										}
									}
								}
							}
						case map[string]any:
							var secs, nanos float64
							hasSecs := false
							for _, key := range []string{"seconds", "1"} {
								if n, ok := p[key].(json.Number); ok {
									if sf, err := n.Float64(); err == nil {
										secs = sf
										hasSecs = true
										break
									}
								}
							}
							if hasSecs {
								for _, key := range []string{"nanos", "2"} {
									if n, ok := p[key].(json.Number); ok {
										if nf, err := n.Float64(); err == nil {
											nanos = nf
											break
										}
									}
								}
								setRetry(secs + nanos/1e9)
							}
						}
					case strings.Contains(typeURL, "ErrorInfo") && len(v) >= 4:
						if pairs, ok := v[3].([]any); ok {
							for _, rawPair := range pairs {
								if pair, ok := rawPair.([]any); ok && len(pair) >= 2 {
									k, ok1 := pair[0].(string)
									if ok1 && pair[1] != nil {
										metadata[k] = stringifyScalar(pair[1])
									}
								}
							}
						}
					case strings.Contains(typeURL, "QuotaFailure"):
						if viols, ok := v[1].([]any); ok {
							for _, rawViol := range viols {
								if viol, ok := rawViol.([]any); ok && len(viol) >= 2 {
									if s, ok := viol[0].(string); ok && s != "" {
										if _, exists := metadata["subject"]; !exists {
											metadata["subject"] = s
										}
									}
									if d, ok := viol[1].(string); ok && d != "" {
										if _, exists := metadata["description"]; !exists {
											metadata["description"] = d
										}
									}
								}
							}
						}
					case strings.Contains(typeURL, "GeminiApiErrorDetails"):
						payload := any(v)
						if len(v) == 2 {
							switch inner := v[1].(type) {
							case []any, map[string]any:
								payload = inner
							}
						}
						if viols, ok := getJSPBField(payload, jspbFieldViolationsContainer).([]any); ok {
							for _, viol := range viols {
								if s, ok := getJSPBField(viol, jspbFieldViolationSubject).(string); ok && s != "" {
									if _, exists := metadata["subject"]; !exists {
										metadata["subject"] = s
									}
								}
								if d, ok := getJSPBField(viol, jspbFieldViolationDesc).(string); ok && d != "" {
									if _, exists := metadata["description"]; !exists {
										metadata["description"] = d
									}
								}
								if m, ok := getJSPBField(viol, jspbFieldViolationMetric).(string); ok && m != "" {
									if _, exists := metadata["quota_metric"]; !exists {
										metadata["quota_metric"] = m
									}
								}
								if p := getJSPBField(viol, jspbFieldViolationPeriod); p != nil {
									if _, exists := metadata["quota_period"]; !exists {
										metadata["quota_period"] = stringifyScalar(p)
									}
								}
							}
						}
						if reset := getJSPBField(payload, jspbFieldResetTimestamp); reset != nil {
							metadata["reset_hint"] = stringifyScalar(reset)
						}
					}
				}
			}
			for _, item := range v {
				walk(item, depth+1)
			}
		case map[string]any:
			if rd, ok := v["retryDelay"].(string); ok {
				if m := quotaDurationStrRe.FindStringSubmatch(strings.TrimSpace(rd)); len(m) == 3 {
					if val, err := strconv.ParseFloat(m[1], 64); err == nil {
						setRetry(parseDurationSeconds(val, m[2]))
					}
				}
			}
			if qm, ok := v["quotaMetric"].(string); ok && qm != "" {
				if _, exists := metadata["quota_metric"]; !exists {
					metadata["quota_metric"] = qm
				}
			}
			if qv, ok := v["quotaValue"]; ok && qv != nil {
				if _, exists := metadata["quota_limit_value"]; !exists {
					metadata["quota_limit_value"] = stringifyScalar(qv)
				}
			}
			if qd, ok := v["quotaDimensions"].(map[string]any); ok {
				if m, ok := qd["model"].(string); ok && m != "" {
					if _, exists := metadata["model"]; !exists {
						metadata["model"] = m
					}
				}
			}
			if desc, ok := v["description"].(string); ok && desc != "" {
				if _, exists := metadata["description"]; !exists {
					metadata["description"] = desc
				}
			}
			if subj, ok := v["subject"].(string); ok && subj != "" {
				if _, exists := metadata["subject"]; !exists {
					metadata["subject"] = subj
				}
			}
			for _, val := range v {
				walk(val, depth+1)
			}
		}
	}
	walk(root, 0)
	return retrySecs, metadata
}

func stringifyScalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func firstSubmatch(re *regexp.Regexp, sources ...string) string {
	for _, src := range sources {
		if src == "" {
			continue
		}
		if m := re.FindStringSubmatch(src); len(m) > 1 {
			return strings.TrimSpace(m[1])
		}
	}
	return ""
}

// ParseQuotaError extracts structured quota and retry metadata from an upstream
// HTTP 429 / RESOURCE_EXHAUSTED body or message.
func ParseQuotaError(rawBody, msg string) *QuotaErrorInfo {
	rawMsg := msg
	if rawMsg == "" {
		rawMsg = rawBody
	}
	info := &QuotaErrorInfo{
		Unit:       "unknown",
		Dimension:  "unknown",
		RawMessage: truncateQuotaText(rawMsg, maxQuotaMsgRunes),
	}
	retrySecs, meta := extractGRPCQuotaDetails(rawBody)
	if retrySecs != nil {
		info.RetryAfterSeconds = retrySecs
	}
	if strings.TrimSpace(msg) == "" && strings.TrimSpace(rawBody) == "" {
		return info
	}
	if m := firstSubmatch(quotaMetricRe, msg, rawBody); m != "" {
		info.Metric = truncateQuotaText(m, maxQuotaMetricRunes)
	} else if qm := meta["quota_metric"]; qm != "" {
		info.Metric = truncateQuotaText(qm, maxQuotaMetricRunes)
	}
	if m := firstSubmatch(quotaLimitRe, msg, rawBody); m != "" {
		if n, err := strconv.Atoi(m); err == nil {
			info.Limit = &n
		}
	} else if ql := meta["quota_limit_value"]; ql != "" {
		if n, err := strconv.Atoi(ql); err == nil {
			info.Limit = &n
		}
	}
	if m := firstSubmatch(quotaModelRe, msg, rawBody); m != "" {
		info.Model = truncateQuotaText(m, maxQuotaMetricRunes)
	} else if md := meta["model"]; md != "" {
		info.Model = truncateQuotaText(md, maxQuotaMetricRunes)
	}
	if m := firstSubmatch(quotaDescRe, msg); m != "" {
		info.Description = truncateQuotaText(m, maxQuotaDescRunes)
	} else if desc := meta["description"]; desc != "" {
		info.Description = truncateQuotaText(desc, maxQuotaDescRunes)
	} else if m := firstSubmatch(quotaDescRe, rawBody); m != "" {
		info.Description = truncateQuotaText(strings.TrimRight(m, `"}])`), maxQuotaDescRunes)
	}
	if info.RetryAfterSeconds == nil {
		for _, src := range []string{msg, rawBody} {
			if src == "" {
				continue
			}
			if m := quotaRetryInRe.FindStringSubmatch(src); len(m) == 3 {
				if val, err := strconv.ParseFloat(m[1], 64); err == nil {
					if clamped, ok := clampRetrySeconds(parseDurationSeconds(val, m[2])); ok {
						info.RetryAfterSeconds = &clamped
						break
					}
				}
			}
		}
	}
	hasLongDuration := false
	if info.RetryAfterSeconds == nil {
		for _, src := range []string{msg, rawBody} {
			if src == "" {
				continue
			}
			if secs, longUnit, ok := parseNaturalDurationSeconds(src); ok {
				if clamped, ok := clampRetrySeconds(secs); ok {
					info.RetryAfterSeconds = &clamped
					hasLongDuration = longUnit
					break
				}
			}
		}
	}
	lower := strings.ToLower(info.Metric + " " + info.Description + " " + meta["quota_period"] + " " + msg)
	switch {
	case strings.Contains(lower, "token"):
		info.Dimension = "token"
	case strings.Contains(lower, "request") || strings.Contains(lower, "queries"):
		info.Dimension = "request"
	}
	switch {
	case info.Limit != nil && *info.Limit == 0:
		info.Unit = "zero"
	case strings.Contains(lower, "per_day") || strings.Contains(lower, "per day") || strings.Contains(lower, "daily") || quotaDayWordRe.MatchString(lower) || hasLongDuration:
		info.Unit = "day"
		info.IsDaily = true
	case strings.Contains(lower, "per_minute") || strings.Contains(lower, "per minute") || quotaMinuteWordRe.MatchString(lower):
		info.Unit = "minute"
	case info.RetryAfterSeconds != nil && *info.RetryAfterSeconds >= 3600:
		info.Unit = "day"
		info.IsDaily = true
	}
	if strings.Contains(lower, "global") || info.Model == "" {
		if info.IsDaily && info.Model == "" && info.Metric != "" && !strings.Contains(lower, "per_model") {
			info.IsGlobal = true
		}
	}
	return info
}
