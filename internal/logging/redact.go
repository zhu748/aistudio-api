// Redact credentials from free text, URL paths, queries and proxy userinfo.
//
// Ported from the Python implementation (infrastructure/utils/redaction.py):
// the same eight pattern families are applied in the same order so logs and
// management-panel responses mask identical spans.
package logging

import (
	"bytes"
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"unicode"
)

var (
	urlUserinfoRe = regexp.MustCompile(`(?i)(https?|socks5h?|turns?|sstp):(//)?[^\s/?"'<>]+@`)
	keyPathRe     = regexp.MustCompile(`(?i)(/api-keys/)[^\s?"'<>]+`)
	querySecretRe = regexp.MustCompile(`(?i)([?&](?:key|api[_-]?key|token|access[_-]?token|refresh[_-]?token|ticket|password|passwd|pass|pwd|secret|auth|session|run_key)=)[^&\s"'<>]+`)
	bearerRe      = regexp.MustCompile(`(?i)\b(Bearer\s+)[^\s,;"'<>]+`)
	authHeaderRe  = regexp.MustCompile(`(?i)((?:Proxy-)?Authorization:\s*)[^\r\n]+`)
	cookieHeadRe  = regexp.MustCompile(`(?i)((?:Set-)?Cookie:\s*)[^\r\n]+`)
	// turn/turns/sstp bridge URIs (RFC 7065 no-slash form included) carry
	// user:pass@host userinfo too; mask alongside http/socks5.
	bareUserinfoRe = regexp.MustCompile(`([\w.%+-]+):([^\s/@"'<>]+)@([\w.-]+(?::\d{1,5})?)`)
	namedSecretRe  = regexp.MustCompile(`(?i)((?:password|passwd|secret|api[_-]?key|access[_-]?token|refresh[_-]?token|session[_-]?token|SAPISIDHASH|SAPISID|__Secure-[13]P(?:A?P?I?SID(?:TS|CC)?)|__Host-[13]PLSID|__Host-GAPS|__Secure-STRP|__Secure-OSID|OSID|LSID|HSID|SSID|APISID|SIDCC|NID|\bSID\b)\s*[=:]\s*)[^\s;,"'<>]+`)
	jsonSecretRe   = regexp.MustCompile(`(?i)("(?:authorization|proxy-authorization|cookie|set-cookie|password|passwd|secret|api[_-]?key|x-api-key|x-goog-api-key|x-aistudio-run-key|access[_-]?token|refresh[_-]?token|session[_-]?token|sapisidhash|sapisid|__Secure-[13]P(?:A?P?I?SID(?:TS|CC)?)|__Host-[13]PLSID|__Host-GAPS|__Secure-STRP|__Secure-OSID|osid|lsid|hsid|ssid|apisid|sidcc|nid|sid)"\s*:\s*)"(?:\\.|[^"\\])*(?:"|(?:\\)?$)`)
)

// TextPrefix bounds retained diagnostic text by Unicode code points. A short
// slice of a very large input must not keep its original backing store alive.
func TextPrefix(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	n := 0
	for pos := range value {
		if n >= limit {
			return strings.Clone(value[:pos])
		}
		n++
	}
	return value
}

// RedactText masks credentials inside free-form text (log messages, panel
// payloads). It is a faithful port of the Python redact_text pipeline.
func RedactText(value string) string {
	return redactText(value, false)
}

func redactText(text string, owned bool) string {
	if text == "" {
		return ""
	}
	// ReplaceAllString returns a copy even on a miss. Do not scan twice
	// with MatchString first: the first hit may be at the end of a long line.
	replace := func(pattern *regexp.Regexp, replacement string) {
		text = pattern.ReplaceAllString(text, replacement)
		owned = true
	}
	// Only skip a pattern when a required literal is absent. Keep the
	// original ordering, checking the text produced by each prior step.
	if strings.Contains(text, "@") {
		replace(urlUserinfoRe, "${1}://***@")
	}
	if strings.Contains(text, `"`) && strings.Contains(text, ":") {
		replace(jsonSecretRe, `${1}"***"`)
	}
	if strings.Contains(text, "/") && strings.Contains(text, "-") {
		replace(keyPathRe, "${1}***")
	}
	if strings.ContainsAny(text, "?&") && strings.Contains(text, "=") {
		replace(querySecretRe, "${1}***")
	}
	// These header names end in "n:" and "e:" respectively. The letters
	// n, e and the initial b of Bearer have only ASCII case variants.
	if strings.Contains(text, "n:") || strings.Contains(text, "N:") {
		replace(authHeaderRe, "${1}***")
	}
	if (strings.Contains(text, "b") || strings.Contains(text, "B")) &&
		strings.ContainsAny(text, " \t\n\f\r") {
		replace(bearerRe, "${1}***")
	}
	if strings.Contains(text, "e:") || strings.Contains(text, "E:") {
		replace(cookieHeadRe, "${1}***")
	}
	if strings.Contains(text, "@") {
		text = redactBareUserinfo(text)
	}
	// A final separator alone cannot introduce a value.
	if i := strings.IndexAny(text, ":="); i >= 0 && i+1 < len(text) {
		replace(namedSecretRe, "${1}***")
	}
	if !owned {
		// Avoid retaining a large backing string in the log ring or timeline.
		return strings.Clone(text)
	}
	return text
}

// redactBareUserinfo replaces "user:pass@" (no URL scheme prefix, e.g.
// hand-edited config.yaml values) with "***@" while keeping the host.
//
// The Python pattern uses lookbehind/lookahead boundaries that RE2 does not
// support, so the boundary checks are done procedurally: the char before the
// match must not be a word char or ".", "/", "-" (multibyte runes count as
// word chars, matching Python's unicode \w), and the match must be followed
// by a host terminator: end of string or one of / ? whitespace " ' < >.
func redactBareUserinfo(text string) string {
	var out strings.Builder
	last := 0
	for _, loc := range bareUserinfoRe.FindAllStringSubmatchIndex(text, -1) {
		start, hostStart, hostEnd := loc[0], loc[6], loc[7]
		if start > 0 {
			prev := text[start-1]
			if isWordByte(prev) || prev == '.' || prev == '/' || prev == '-' || prev >= 0x80 {
				continue // inside a larger token (or already-masked URL): skip
			}
		}
		if hostEnd < len(text) {
			next := text[hostEnd]
			switch next {
			case '/', '?', ' ', '\t', '\n', '\r', '\v', '\f', '"', '\'', '<', '>':
			default:
				continue // not a host-like suffix: avoid eating emails etc.
			}
		}
		out.WriteString(text[last:start])
		out.WriteString("***@")
		out.WriteString(text[hostStart:hostEnd])
		last = hostEnd
	}
	out.WriteString(text[last:])
	return out.String()
}

func isWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

var strongSensitiveSegments = map[string]bool{
	"authorization": true,
	"cookie":        true,
	"password":      true,
	"passwd":        true,
	"secret":        true,
	"credential":    true,
	"credentials":   true,
	"proof":         true,
	"ticket":        true,
	"sapisid":       true,
	"apisid":        true,
	"sapisidhash":   true,
	"psid":          true,
	"psidts":        true,
	"osid":          true,
	"hsid":          true,
	"ssid":          true,
	"papisid":       true,
	"sid":           true,
	"sidcc":         true,
	"cookies":       true,
}

var weakSensitiveSegments = map[string]bool{
	"key":     true,
	"keys":    true,
	"token":   true,
	"auth":    true,
	"session": true,
}

func keySegments(key string) []string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return nil
	}
	var segments []string
	var cur strings.Builder
	runes := []rune(trimmed)
	flush := func() {
		if cur.Len() > 0 {
			segments = append(segments, cur.String())
			cur.Reset()
		}
	}
	for i, r := range runes {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlnum {
			flush()
			continue
		}
		if i > 0 && cur.Len() > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur.WriteRune(unicode.ToLower(r))
	}
	flush()
	return segments
}

// IsSensitiveKey reports whether a JSON/query/header field name carries credentials.
func IsSensitiveKey(key string) bool {
	if strings.EqualFold(strings.TrimSpace(key), "yaml_content") {
		return true
	}
	segs := keySegments(key)
	if len(segs) == 0 {
		return false
	}
	hasPage := false
	for _, seg := range segs {
		if strongSensitiveSegments[seg] {
			return true
		}
		if seg == "page" {
			hasPage = true
		}
	}
	if hasPage {
		return false
	}
	return weakSensitiveSegments[segs[len(segs)-1]]
}

// DiagnosticHeaderValue uses the header name as well as the value; opaque
// tokens in custom headers cannot be recognized by a free-text matcher.
func DiagnosticHeaderValue(name, value string) string {
	if IsSensitiveKey(name) {
		return "[REDACTED]"
	}
	return RedactText(value)
}

// MaskJSONValue recursively masks credential fields inside parsed JSON structures.
func MaskJSONValue(value any) any {
	return maskJSONTree(value, make(map[string]bool), false)
}

func maskJSONTree(value any, cache map[string]bool, owned bool) any {
	switch v := value.(type) {
	case map[string]any:
		out := v
		if !owned {
			out = make(map[string]any, len(v))
		}
		for k, entry := range v {
			hidden, ok := cache[k]
			if !ok {
				hidden = IsSensitiveKey(k)
				if len(cache) < 128 {
					cache[k] = hidden
				}
			}
			if hidden {
				out[k] = "***"
			} else {
				out[k] = maskJSONTree(entry, cache, owned)
			}
		}
		return out
	case []any:
		out := v
		if !owned {
			out = make([]any, len(v))
		}
		for i, entry := range v {
			out[i] = maskJSONTree(entry, cache, owned)
		}
		return out
	case string:
		return redactText(v, owned)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		return v
	default:
		return value
	}
}

// MaskJSONBytes parses raw JSON, masks sensitive keys and string spans, and re-marshals it.
func MaskJSONBytes(raw []byte) ([]byte, bool) {
	var parsed any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber() // Preserve integer IDs and decimal literals in diagnostic payloads.
	if err := decoder.Decode(&parsed); err != nil || len(bytes.Trim(raw[decoder.InputOffset():], " \n\r\t")) != 0 {
		return nil, false
	}
	// This tree belongs only to the decoder. Unlike MaskJSONValue we
	// can reuse its strings, maps and lists without affecting the caller.
	masked := maskJSONTree(parsed, make(map[string]bool), true)
	out, err := json.Marshal(masked)
	if err != nil {
		return nil, false
	}
	return out, true
}

// MaskEmail masks an email address as u***3@gmail.com matching Python's mask_email.
func MaskEmail(email string) string {
	trimmed := strings.TrimSpace(email)
	if trimmed == "" || !strings.Contains(trimmed, "@") {
		return trimmed
	}
	local, domain, _ := strings.Cut(trimmed, "@")
	runes := []rune(local)
	if len(runes) == 0 {
		return "***@" + domain
	}
	if len(runes) <= 2 {
		return string(runes[:1]) + "***@" + domain
	}
	return string(runes[:1]) + "***" + string(runes[len(runes)-1:]) + "@" + domain
}
