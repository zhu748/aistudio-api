package accounts

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
)

var (
	cookiePrefixRe   = regexp.MustCompile(`(?i)^[\s\x{FEFF}]*(?:cookie:[\s\x{FEFF}]*)*`)
	proxyLineRe      = regexp.MustCompile(`(?i)\b(?:https?|socks5h?|turns?|sstp)://[^\s;,"']+|\b(?:turns?|sstp):[^\s;,"']+@[^\s;,"']+|\b(?:turns?|sstp):[A-Za-z0-9.\[\]-]+:\d{1,5}(?:[/?][^\s;,"']*)?|\b(?:\d{1,3}\.){3}\d{1,3}:\d{2,5}\b`)
	cookieKVPrefixRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+=`)
	standaloneAuthRe = regexp.MustCompile(`(?i)^u/\d+$`)
)

var discardableImportCookies = map[string]bool{
	"_ga": true, "_gid": true, "_gat": true, "_gcl_au": true,
	"1P_JAR": true, "DV": true, "AEC": true, "NID": true,
	"OSID": true, "__Secure-OSID": true,
}

var cookieAttributes = map[string]bool{
	"domain": true, "path": true, "expires": true, "samesite": true,
	"secure": true, "httponly": true, "priority": true, "hostonly": true,
}

func acceptImportedCookie(name, value string) (string, string, bool) {
	name = strings.TrimSpace(name)
	value = strings.TrimSpace(value)
	if name == "" {
		return "", "", false
	}
	if cookieAttributes[strings.ToLower(name)] {
		return "", "", false
	}
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	if strings.HasPrefix(name, "__Host-") && name != "__Host-1PLSID" && name != "__Host-3PLSID" {
		return "", "", false
	}
	if discardableImportCookies[name] {
		return "", "", false
	}
	if strings.HasPrefix(name, "_ga_") || strings.HasPrefix(name, "_gcl_") {
		return "", "", false
	}
	return name, value, true
}

func isPreferredGoogleDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	return d == ".google.com" || d == "google.com"
}

func putCookieWithDomain(out map[string]string, preferred map[string]bool, name, value, domain string) {
	n, v, ok := acceptImportedCookie(name, value)
	if !ok {
		return
	}
	pref := isPreferredGoogleDomain(domain)
	if _, exists := out[n]; exists && preferred[n] && !pref {
		return
	}
	out[n] = v
	if pref {
		preferred[n] = true
	}
}

func stripProxyFromText(text, proxy string) string {
	if proxy == "" {
		return text
	}
	quoted := regexp.QuoteMeta(proxy)
	re := regexp.MustCompile(`(?:\s*\+\s*` + quoted + `|` + quoted + `\s*\+\s*|` + quoted + `)`)
	return re.ReplaceAllString(text, " ")
}

// ParseRawCookies accepts cookie headers, JSON, Netscape rows or key=value lines.
func ParseRawCookies(raw string) (map[string]string, error) {
	text := strings.TrimPrefix(raw, "\ufeff")
	text = cookiePrefixRe.ReplaceAllString(text, "")
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []map[string]any
		if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
			out := map[string]string{}
			preferred := map[string]bool{}
			for _, item := range arr {
				name, ok1 := item["name"].(string)
				value, ok2 := item["value"].(string)
				if ok1 && ok2 {
					domain, _ := item["domain"].(string)
					putCookieWithDomain(out, preferred, name, value, domain)
				}
			}
			if len(out) > 0 {
				return out, nil
			}
		}
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
			if s, ok := obj["cookie"].(string); ok {
				return ParseCookieString(s), nil
			}
			switch v := obj["cookies"].(type) {
			case string:
				return ParseCookieString(v), nil
			case []any:
				out := map[string]string{}
				preferred := map[string]bool{}
				for _, item := range v {
					switch x := item.(type) {
					case map[string]any:
						if n, ok := x["name"].(string); ok {
							if val, ok := x["value"].(string); ok {
								domain, _ := x["domain"].(string)
								putCookieWithDomain(out, preferred, n, val, domain)
							}
						}
					case string:
						for k, val := range ParseCookieString(x) {
							out[k] = val
						}
					}
				}
				return out, nil
			case map[string]any:
				out := map[string]string{}
				for k, val := range v {
					if s, ok := val.(string); ok {
						if n, clean, ok := acceptImportedCookie(k, s); ok {
							out[n] = clean
						}
					}
				}
				return out, nil
			}
			// Flat JSON map: {"__Secure-1PSID": "...", "SAPISID": "..."}
			out := map[string]string{}
			for k, val := range obj {
				if s, ok := val.(string); ok {
					if n, clean, ok := acceptImportedCookie(k, s); ok {
						out[n] = clean
					}
				}
			}
			if len(out) > 0 {
				return out, nil
			}
		}
	}
	out := map[string]string{}
	preferred := map[string]bool{}
	// Netscape tab-separated rows.
	if strings.Contains(trimmed, "\t") {
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimRight(line, "\r")
			trimmedLine := strings.TrimSpace(line)
			if trimmedLine == "" {
				continue
			}
			httpOnly := strings.HasPrefix(trimmedLine, "#HttpOnly_")
			if strings.HasPrefix(trimmedLine, "#") && !httpOnly {
				continue
			}
			fields := strings.Split(line, "\t")
			if len(fields) >= 7 {
				domain := strings.TrimPrefix(strings.TrimSpace(fields[0]), "#HttpOnly_")
				name := strings.TrimPrefix(fields[5], "#HttpOnly_")
				putCookieWithDomain(out, preferred, name, fields[6], domain)
			}
		}
	}
	if len(out) == 0 {
		out = ParseCookieString(trimmed)
	}
	return out, nil
}

// ParseCookieString parses a Cookie header string, stripping any embedded
// proxy URI (including '+proxy' and 'proxy+' delimiters).
func ParseCookieString(raw string) map[string]string {
	cleaned := raw
	if proxy := ExtractProxyFromText(cleaned); proxy != "" {
		cleaned = stripProxyFromText(cleaned, proxy)
	}
	out := map[string]string{}
	for _, part := range strings.FieldsFunc(cleaned, func(r rune) bool { return r == ';' || r == '\n' || r == '\r' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		idx := strings.Index(part, "=")
		if idx <= 0 {
			continue
		}
		if name, value, ok := acceptImportedCookie(part[:idx], part[idx+1:]); ok {
			out[name] = value
		}
	}
	return out
}

// HasCoreCookies reports whether the set contains usable authentication.
func HasCoreCookies(cookies map[string]string) bool {
	for _, k := range []string{"__Secure-1PSID", "__Secure-3PSID", "SAPISID", "__Secure-3PAPISID", "__Secure-1PAPISID"} {
		if strings.TrimSpace(cookies[k]) != "" {
			return true
		}
	}
	return false
}

// LoadCookiesFromAuthFile reads cookies from an auth.json file.
func LoadCookiesFromAuthFile(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Cookies []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"cookies"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, c := range doc.Cookies {
		if c.Name != "" {
			out[c.Name] = c.Value
		}
	}
	return out, nil
}

// trimCookieTailFromProxy trims an appended "+COOKIE=value" segment that was
// glued onto a proxy URL (e.g. "http://127.0.0.1:7890+SID=abc").
func trimCookieTailFromProxy(candidate string) string {
	start := 0
	if at := strings.LastIndex(candidate, "@"); at >= 0 {
		start = at + 1
	} else if sep := strings.Index(candidate, "://"); sep >= 0 {
		start = sep + 3
	} else if colon := strings.Index(candidate, ":"); colon >= 0 {
		start = colon + 1
	}
	tail := candidate[start:]
	search := 0
	for {
		idx := strings.IndexByte(tail[search:], '+')
		if idx < 0 {
			return candidate
		}
		pos := search + idx
		if cookieKVPrefixRe.MatchString(tail[pos+1:]) {
			return candidate[:start+pos]
		}
		search = pos + 1
	}
}

// ExtractProxyFromText finds a proxy URL embedded in pasted text.
func ExtractProxyFromText(text string) string {
	for _, match := range proxyLineRe.FindAllString(text, -1) {
		candidate := trimCookieTailFromProxy(match)
		candidate = strings.TrimRight(candidate, ".,;)")
		if looksLikeProxy(candidate) {
			return candidate
		}
	}
	return ""
}

func looksLikeProxy(candidate string) bool {
	lower := strings.ToLower(candidate)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "socks5://") || strings.HasPrefix(lower, "socks5h://") ||
		strings.HasPrefix(lower, "turn://") || strings.HasPrefix(lower, "turns://") ||
		strings.HasPrefix(lower, "sstp://") ||
		strings.HasPrefix(lower, "turn:") || strings.HasPrefix(lower, "turns:") ||
		strings.HasPrefix(lower, "sstp:") {
		return true
	}
	parts := strings.Split(candidate, ":")
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}

// SplitCookieEntries splits multi-account env cookie text into distinct entries.
func SplitCookieEntries(raw string) []string {
	rawNorm := strings.ReplaceAll(raw, "\r\n", "\n")
	trimmedRaw := strings.TrimSpace(rawNorm)
	if trimmedRaw == "" {
		return nil
	}
	// Check whole-payload JSON before unescaping literal \n so JSON strings
	// containing escaped newlines are preserved intact.
	if strings.HasPrefix(trimmedRaw, "[") && strings.HasSuffix(trimmedRaw, "]") {
		var strList []string
		if json.Unmarshal([]byte(trimmedRaw), &strList) == nil && len(strList) > 0 {
			var out []string
			for _, item := range strList {
				if s := strings.TrimSpace(item); s != "" {
					out = append(out, s)
				}
			}
			return out
		}
		var tmp any
		if json.Unmarshal([]byte(trimmedRaw), &tmp) == nil {
			return []string{trimmedRaw}
		}
	}
	if strings.HasPrefix(trimmedRaw, "{") && strings.HasSuffix(trimmedRaw, "}") {
		var tmp any
		if json.Unmarshal([]byte(trimmedRaw), &tmp) == nil {
			return []string{trimmedRaw}
		}
	}
	normalized := strings.ReplaceAll(rawNorm, `\n`, "\n")
	var entries []string
	var current []string
	seenCore := map[string]bool{}
	flush := func() {
		if len(current) > 0 {
			entries = append(entries, strings.Join(current, "\n"))
			current = nil
			seenCore = map[string]bool{}
		}
	}
	for _, line := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed == "---" {
			flush()
			continue
		}
		// Standalone u/<N> line following a flushed single-line entry attaches to it.
		if standaloneAuthRe.MatchString(trimmed) {
			if len(current) == 0 && len(entries) > 0 {
				entries[len(entries)-1] += "\n" + trimmed
			} else {
				current = append(current, trimmed)
			}
			continue
		}
		// Single-line JSON cookie entry.
		if (strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) ||
			(strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) {
			flush()
			entries = append(entries, trimmed)
			continue
		}
		// Netscape tab-separated row belongs to current multi-line block.
		if strings.Count(line, "\t") >= 6 {
			current = append(current, line)
			continue
		}
		// Standard semicolon-separated Cookie header line is a complete account entry.
		if strings.Contains(trimmed, ";") && strings.Contains(trimmed, "=") {
			flush()
			entries = append(entries, trimmed)
			continue
		}
		// Multi-line key=value block: flush if a core cookie key repeats (new account without blank line).
		if idx := strings.Index(trimmed, "="); idx > 0 {
			key := strings.TrimSpace(trimmed[:idx])
			switch key {
			case "SID", "__Secure-1PSID", "__Secure-3PSID", "SAPISID", "__Secure-1PAPISID", "__Secure-3PAPISID":
				if seenCore[key] {
					flush()
				}
				seenCore[key] = true
			}
		}
		current = append(current, line)
	}
	flush()
	return entries
}
