// Package transport implements the Firefox-shaped HTTP/2 upstream transport.
package transport

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// MinimalCookieWhitelist is the core cookie set sent upstream.
var MinimalCookieWhitelist = map[string]bool{
	"SID": true, "HSID": true, "SSID": true, "APISID": true, "SAPISID": true,
	"__Secure-1PSID": true, "__Secure-3PSID": true, "__Secure-1PAPISID": true,
	"__Secure-3PAPISID": true, "__Secure-1PSIDTS": true, "__Secure-3PSIDTS": true,
	"SIDCC": true, "__Secure-1PSIDCC": true, "__Secure-3PSIDCC": true,
	"__Secure-STRP": true, "SEARCH_SAMESITE": true,
}

// AccountHostOnlyCookies are cookies tied to the account host.
var AccountHostOnlyCookies = map[string]bool{
	"LSID": true, "__Host-1PLSID": true, "__Host-3PLSID": true,
	"__Host-GAPS": true, "ACCOUNT_CHOOSER": true,
}

// RotateCookieWhitelist is the cookie set allowed to rotate.
var RotateCookieWhitelist = func() map[string]bool {
	m := map[string]bool{}
	for k := range MinimalCookieWhitelist {
		m[k] = true
	}
	for k := range AccountHostOnlyCookies {
		m[k] = true
	}
	return m
}()

// RotatingSessionCookieNames are the rolling session cookies.
var RotatingSessionCookieNames = []string{"__Secure-1PSIDTS", "__Secure-3PSIDTS", "SIDCC", "__Secure-1PSIDCC", "__Secure-3PSIDCC"}

// OrderedCookie preserves insertion order for the Cookie header.
type OrderedCookie struct {
	Name  string
	Value string
}

// FilterMinimalCookies drops empty and optionally account-host cookies.
func FilterMinimalCookies(cookies map[string]string, includeHost bool) []OrderedCookie {
	out := make([]OrderedCookie, 0, len(cookies))
	for k, v := range cookies {
		if v == "" {
			continue
		}
		if !MinimalCookieWhitelist[k] {
			if !includeHost || !AccountHostOnlyCookies[k] {
				continue
			}
		}
		out = append(out, OrderedCookie{k, v})
	}
	sortCookies(out)
	return out
}

func sortCookies(cookies []OrderedCookie) {
	// Stable preference: rotating session cookies first, then core auth, then rest,
	// with deterministic name tie-breaking so Cookie headers & WAA cache keys stay stable.
	score := func(name string) int {
		switch name {
		case "__Secure-1PSIDTS", "__Secure-3PSIDTS", "SIDCC", "__Secure-1PSIDCC", "__Secure-3PSIDCC":
			return 0
		case "SID", "HSID", "SSID", "APISID", "SAPISID", "__Secure-1PSID", "__Secure-3PSID", "__Secure-1PAPISID", "__Secure-3PAPISID":
			return 1
		default:
			return 2
		}
	}
	for i := 1; i < len(cookies); i++ {
		for j := i; j > 0; j-- {
			sj, sp := score(cookies[j].Name), score(cookies[j-1].Name)
			if sj < sp || (sj == sp && cookies[j].Name < cookies[j-1].Name) {
				cookies[j], cookies[j-1] = cookies[j-1], cookies[j]
			} else {
				break
			}
		}
	}
}

// CookieHeader joins ordered cookies.
func CookieHeader(cookies []OrderedCookie) string {
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if c.Value == "" {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// CalculateSAPISIDHASH builds the SAPISIDHASH authorization header.
func CalculateSAPISIDHASH(cookies map[string]string) string {
	sapisid := cookies["SAPISID"]
	if sapisid == "" {
		sapisid = cookies["__Secure-3PAPISID"]
	}
	if sapisid == "" {
		sapisid = cookies["APISID"]
	}
	if sapisid == "" {
		return ""
	}
	oneP := cookies["__Secure-1PAPISID"]
	if oneP == "" {
		oneP = sapisid
	}
	threeP := cookies["__Secure-3PAPISID"]
	if threeP == "" {
		threeP = sapisid
	}
	ts := time.Now().Unix()
	hash := func(val string) string {
		sum := sha1.Sum([]byte(fmt.Sprintf("%d %s https://aistudio.google.com", ts, val)))
		return hex.EncodeToString(sum[:])
	}
	return fmt.Sprintf("SAPISIDHASH %d_%s SAPISID1PHASH %d_%s SAPISID3PHASH %d_%s",
		ts, hash(sapisid), ts, hash(oneP), ts, hash(threeP))
}

const defaultAPIKey = "AIzaSyDdP816MREB3SkjZO04QXbjsigfcI0GWOs"

func envOr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

var (
	ext519733851Prefix, _ = hex.DecodeString("0800120142300138044000500458036202")
	// field 14 = 1 matches both protrial and paid-pro 2026-12 captures.
	ext519733851Suffix, _ = hex.DecodeString("70017801900100980101")
)

func buildExt519733851Bin(region string) string {
	raw := make([]byte, 0, len(ext519733851Prefix)+len(region)+len(ext519733851Suffix))
	raw = append(raw, ext519733851Prefix...)
	raw = append(raw, region...)
	raw = append(raw, ext519733851Suffix...)
	return base64.StdEncoding.EncodeToString(raw)
}

// DefaultHeaders returns the maker-suite headers.
func DefaultHeaders(authUser string, tier string) map[string]string {
	region := strings.ToUpper(envOr("AISTUDIO_REGION", "US"))
	if len(region) != 2 || !isASCIIAlpha(region) {
		region = "US"
	}
	ext := buildExt519733851Bin(region)
	if authUser == "" {
		authUser = "0"
	}
	h := map[string]string{
		"Content-Type":             "application/json+protobuf",
		"X-User-Agent":             "grpc-web-javascript/0.1",
		"X-Goog-Api-Key":           defaultAPIKey,
		"X-Goog-AuthUser":          authUser,
		"X-Goog-Ext-519733851-Bin": ext,
		"Origin":                   "https://aistudio.google.com",
		"Referer":                  "https://aistudio.google.com/",
		"User-Agent":               "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:152.0) Gecko/20100101 Firefox/152.0",
		"Accept":                   "*/*",
		"Accept-Language":          envOr("AISTUDIO_ACCEPT_LANGUAGE", "zh-CN,zh;q=0.9"),
		"Sec-Fetch-Site":           "same-site",
		"Sec-Fetch-Mode":           "cors",
		"Sec-Fetch-Dest":           "empty",
		"Te":                       "trailers",
	}
	if hv := tierHeaderValue(tier); hv != "" {
		h["X-AIStudio-G1-Tier"] = hv
	}
	return h
}

func isASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if !(s[i] >= 'A' && s[i] <= 'Z' || s[i] >= 'a' && s[i] <= 'z') {
			return false
		}
	}
	return true
}

func tierHeaderValue(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "pro", "pro_trial", "pro-trial", "protrial", "trial_pro", "trial-pro", "trialpro":
		return "TIER1"
	case "ultra", "ultra_20x":
		return "TIER2"
	case "plus":
		return "TIER0"
	default:
		return ""
	}
}

// jsonUnmarshal is a small helper for strict JSON parsing.
func jsonUnmarshal(text string, v any) error { return json.Unmarshal([]byte(text), v) }

// NormalizeBenefitTier normalizes a tier string.
func NormalizeBenefitTier(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "pro_trial", "pro-trial", "protrial", "trial_pro", "trial-pro", "trialpro":
		return "Pro_Trial"
	case "pro":
		return "Pro"
	case "ultra":
		return "Ultra"
	case "ultra_20x":
		return "Ultra_20X"
	case "plus":
		return "Plus"
	default:
		return "Free"
	}
}

// BenefitTierDetails captures the parsed GetAiStudioBenefitTier response fields.
// Per AI Studio's _b module (_.OE): slot [0] is the tier enum (1=Pro, 2=Ultra,
// 3=Plus), and slot [2] is the paid-subscription boolean (0/false = Trial,
// 1/true or omitted = Paid).
type BenefitTierDetails struct {
	Tier    string
	IsTrial bool
	Flag1   any
	Flag2   any
	Raw     []any
}

func isJSONFalseOrZero(v any) bool {
	switch x := v.(type) {
	case bool:
		return !x
	case float64:
		return x == 0
	default:
		return false
	}
}

// ParseBenefitTierDetails parses the GetAiStudioBenefitTier response.
// Tier is "" when the payload is non-JSON (e.g. HTML login redirect) so callers
// do not silently downgrade paid accounts to Free.
func ParseBenefitTierDetails(body string) BenefitTierDetails {
	text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body), ")]}'"))
	text = strings.TrimLeft(text, " \t\r\n")
	if strings.HasPrefix(text, "[,") {
		text = "[null," + text[2:]
	}
	var root any
	if err := jsonUnmarshal(text, &root); err != nil {
		return BenefitTierDetails{}
	}
	list, ok := root.([]any)
	if !ok {
		return BenefitTierDetails{}
	}
	details := BenefitTierDetails{Tier: "Free", Raw: list}
	if len(list) > 1 {
		details.Flag1 = list[1]
	}
	if len(list) > 2 {
		details.Flag2 = list[2]
		if isJSONFalseOrZero(list[2]) {
			details.IsTrial = true
		}
	}
	if len(list) > 0 {
		if n, ok := list[0].(float64); ok {
			switch int(n) {
			case 1:
				if details.IsTrial {
					details.Tier = "Pro_Trial"
				} else {
					details.Tier = "Pro"
				}
			case 2:
				details.Tier = "Ultra"
			case 3:
				details.Tier = "Plus"
			default:
				details.Tier = "Free"
			}
		}
	}
	return details
}

// ParseBenefitTierResponse parses the GetAiStudioBenefitTier response.
// Returns "" when the payload is non-JSON (e.g. HTML login redirect) so callers
// do not silently downgrade paid accounts to Free.
func ParseBenefitTierResponse(body string) string {
	return ParseBenefitTierDetails(body).Tier
}

// VisitID returns a per-scope stable visit id.
func VisitID(scope string) string {
	h := fnv.New64a()
	h.Write([]byte(scope))
	raw := h.Sum(nil)
	return "v1_" + base64.StdEncoding.EncodeToString(raw[:8])
}

// NormalizeProxyURL normalizes bare host:port and host:port:user:pass proxy strings.
func NormalizeProxyURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	lower := strings.ToLower(raw)
	if lower == "direct" || lower == "none" || lower == "off" || lower == "直连" || lower == "无代理" {
		return ""
	}
	if strings.Contains(lower, "://") ||
		strings.HasPrefix(lower, "turn:") ||
		strings.HasPrefix(lower, "turns:") ||
		strings.HasPrefix(lower, "sstp:") {
		return raw
	}
	// Bracketed IPv6 literal like [::1]:8080 must not be split as host:port:user:pass.
	if strings.HasPrefix(raw, "[") {
		return "http://" + raw
	}
	// curl-style host:port:user:pass (only when port is a valid integer).
	parts := strings.Split(raw, ":")
	if len(parts) == 4 {
		if p, err := strconv.Atoi(parts[1]); err == nil && p >= 1 && p <= 65535 && parts[0] != "" {
			return "http://" + urlUserPassword(parts[2], parts[3]) + "@" + parts[0] + ":" + parts[1]
		}
	}
	if len(parts) >= 2 {
		return "http://" + raw
	}
	return raw
}

func urlUserPassword(user, pass string) string {
	u := &url.URL{User: url.UserPassword(user, pass)}
	return u.User.String()
}

// IsLocalhost reports whether host is loopback or wildcard bind address.
func IsLocalhost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "localhost" || h == "0.0.0.0" || h == "::" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}

// HashKey returns a short sha256 prefix for identifiers.
func HashKey(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])[:12]
}

// ParseInt coerces an integer string.
func ParseInt(v string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	return n, err == nil
}
