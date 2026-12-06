// Redact credentials from free text, URL paths, queries and proxy userinfo.
//
// Ported from the Python implementation (infrastructure/utils/redaction.py):
// the same eight pattern families are applied in the same order so logs and
// management-panel responses mask identical spans.
package logging

import (
	"regexp"
	"strings"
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

// RedactText masks credentials inside free-form text (log messages, panel
// payloads). It is a faithful port of the Python redact_text pipeline.
func RedactText(value string) string {
	if value == "" {
		return ""
	}
	text := urlUserinfoRe.ReplaceAllString(value, "${1}://***@")
	text = jsonSecretRe.ReplaceAllString(text, `${1}"***"`)
	text = keyPathRe.ReplaceAllString(text, "${1}***")
	text = querySecretRe.ReplaceAllString(text, "${1}***")
	text = authHeaderRe.ReplaceAllString(text, "${1}***")
	text = bearerRe.ReplaceAllString(text, "${1}***")
	text = cookieHeadRe.ReplaceAllString(text, "${1}***")
	text = redactBareUserinfo(text)
	return namedSecretRe.ReplaceAllString(text, "${1}***")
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
