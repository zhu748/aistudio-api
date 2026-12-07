package api

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	decimalInteger = regexp.MustCompile(`^[+-]?[0-9](?:_?[0-9])*(?:\.0+)?$`)
	decimalNumber  = regexp.MustCompile(`^[+-]?(?:[0-9](?:_?[0-9])*(?:\.(?:[0-9](?:_?[0-9])*)?)?|\.[0-9](?:_?[0-9])*)(?:[eE][+-]?[0-9](?:_?[0-9])*)?$`)
)

func decimalFloat(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if !decimalNumber.MatchString(raw) {
		return 0, false
	}
	n, err := strconv.ParseFloat(raw, 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func parameterBool(raw string) (bool, bool) {
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on", "y", "t":
		return true, true
	case "0", "false", "no", "off", "n", "f":
		return false, true
	default:
		return false, false
	}
}

// Dashboard reads must not turn a malformed filter into a broader result.
// Parse once, take the last value (as Starlette QueryParams does), and never
// include the supplied value in an error. Bare semicolons are ordinary data.
type operationalQuery struct {
	values map[string]string
	err    error
}

func parseOperationalQuery(r *http.Request) *operationalQuery {
	q := &operationalQuery{values: make(map[string]string)}
	for entry := range strings.SplitSeq(r.URL.RawQuery, "&") {
		if entry == "" {
			continue
		}
		key, value, _ := strings.Cut(entry, "=")
		key, keyErr := url.QueryUnescape(key)
		value, valErr := url.QueryUnescape(value)
		if keyErr != nil || valErr != nil || !utf8.ValidString(key) || !utf8.ValidString(value) {
			q.err = fmt.Errorf("invalid query encoding")
			break
		}
		q.values[key] = value
	}
	return q
}

func (q *operationalQuery) invalid(name, rule string) {
	if q.err == nil {
		q.err = fmt.Errorf("invalid query parameter %s: %s", name, rule)
	}
}

func (q *operationalQuery) text(name string, maxRunes int) string {
	raw := q.values[name]
	if maxRunes > 0 && utf8.RuneCountInString(raw) > maxRunes {
		q.invalid(name, fmt.Sprintf("maximum length is %d", maxRunes))
	}
	return raw
}

func (q *operationalQuery) intRange(name string, fallback, lo, hi int) int {
	value, present := q.values[name]
	if !present {
		return fallback
	}
	value = strings.TrimSpace(value)
	if decimalInteger.MatchString(value) {
		digits, _, _ := strings.Cut(value, ".")
		n, err := strconv.Atoi(strings.ReplaceAll(digits, "_", ""))
		if err == nil && n >= lo && n <= hi {
			return n
		}
	}
	q.invalid(name, fmt.Sprintf("expected an integer between %d and %d", lo, hi))
	return fallback
}

func (q *operationalQuery) nonnegative(name string) float64 {
	value, present := q.values[name]
	if !present {
		return 0
	}
	if n, ok := decimalFloat(value); ok && n >= 0 {
		return n
	}
	q.invalid(name, "expected a finite nonnegative number")
	return 0
}

func (q *operationalQuery) boolean(name string) bool {
	value, present := q.values[name]
	if !present {
		return false
	}
	if b, ok := parameterBool(value); ok {
		return b
	}
	q.invalid(name, "expected a boolean")
	return false
}

func (s *Server) validOperationalQuery(w http.ResponseWriter, q *operationalQuery) bool {
	if q.err == nil {
		return true
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeError(w, http.StatusBadRequest, q.err.Error(), "INVALID_ARGUMENT")
	return false
}
