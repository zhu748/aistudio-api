package api

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"aistudioapi/internal/application"
)

var decimalNumber = regexp.MustCompile(`^[+-]?(?:[0-9](?:_?[0-9])*(?:\.(?:[0-9](?:_?[0-9])*)?)?|\.[0-9](?:_?[0-9])*)(?:[eE][+-]?[0-9](?:_?[0-9])*)?$`)

// Dashboard reads must not turn a malformed filter into a broader result.
// Parse once, take the last value (as Starlette QueryParams does), and never
// include the supplied value in an error. Bare semicolons are ordinary data.
type operationalQuery struct {
	values map[string]string
	err    error
}

// Only omission can select the default on a bulk clear. Both callers reject
// the empty string, including malformed or ambiguous options.
func clearOption(raw, name, fallback string) string {
	if raw == "" {
		return fallback
	}
	values, err := url.ParseQuery(raw)
	if err != nil || len(values) != 1 || len(values[name]) != 1 {
		return ""
	}
	return values.Get(name)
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

func (q *operationalQuery) historySearch() string {
	raw := q.values["search"]
	if utf8.RuneCountInString(raw) > 256 {
		q.invalid("search", "maximum length is 256")
	}
	return raw
}

func (q *operationalQuery) intRange(name string, fallback, lo, hi int) int {
	value, present := q.values[name]
	if !present {
		return fallback
	}
	if digits := application.CompatIntegerDigits(value); digits != "" {
		if n, err := strconv.Atoi(digits); err == nil && n >= lo && n <= hi {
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
	value = strings.TrimSpace(value)
	// The decimal grammar excludes NaN and Inf; ParseFloat reports overflow.
	if decimalNumber.MatchString(value) {
		if n, err := strconv.ParseFloat(value, 64); err == nil && n >= 0 {
			if n != 0 {
				return n
			}
			// A nonzero significand may underflow to ±0 without an error.
			// Only a literal zero may select the no-filter sentinel.
			if i := strings.IndexAny(value, "eE"); i >= 0 {
				value = value[:i]
			}
			if !strings.ContainsAny(value, "123456789") {
				return 0
			}
		}
	}
	q.invalid(name, "expected a finite nonnegative number")
	return 0
}

func (q *operationalQuery) boolean(name string) bool {
	value, present := q.values[name]
	if !present {
		return false
	}
	if b, ok := application.CompatBoolString(value); ok {
		return b
	}
	q.invalid(name, "expected a boolean")
	return false
}

func (s *Server) validOperationalQuery(w http.ResponseWriter, q *operationalQuery) bool {
	if q.err == nil {
		return true
	}
	s.writeError(w, http.StatusBadRequest, q.err.Error(), "INVALID_ARGUMENT")
	return false
}
