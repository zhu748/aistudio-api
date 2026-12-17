package wire

import (
	"bytes"
	"fmt"
	"strings"
)

// ValidateJSONSurrogates rejects unpaired Unicode surrogate escapes in raw JSON.
// It reads text synchronously without retaining the input.
func ValidateJSONSurrogates[T ~string | ~[]byte](text T, allowEOF bool) error {
	// Skip the leading unescaped span. Named types use the scalar loop.
	i := 0
	switch raw := any(text).(type) {
	case string:
		i = strings.IndexByte(raw, '\\')
	case []byte:
		i = bytes.IndexByte(raw, '\\')
	}
	if i < 0 {
		return nil
	}
	for i < len(text) {
		c := text[i]
		if c != '\\' {
			i++
			continue
		}
		if i+1 >= len(text) {
			break
		}
		// Skip the whole escape, including an escaped backslash.
		if text[i+1] != 'u' {
			i += 2
			continue
		}
		// Leave malformed escapes to the JSON decoder. Never skip
		// another backslash among the invalid digits.
		if i+6 > len(text) || !validHexDigits(text[i+2:i+6]) {
			i++
			continue
		}
		first, second := text[i+2], text[i+3]
		i += 6
		// Only D8xx–DBxx (high) and DCxx–DFxx (low) need pairing.
		// All verified hex digits other than 0–7 sort at or above 8.
		if (first != 'd' && first != 'D') || second < '8' {
			continue
		}
		rest := text[i:]
		if isLowSurrogateDigit(second) || !matchesLowSurrogate(rest, allowEOF) {
			return fmt.Errorf("Invalid upstream JSON: unpaired Unicode surrogate")
		}
		i += min(6, len(rest))
	}
	return nil
}

// At physical EOF a low surrogate may be incomplete, but every available
// byte must match the same escape as in a complete pair.
func matchesLowSurrogate[T ~string | ~[]byte](s T, allowEOF bool) bool {
	return (len(s) >= 6 || allowEOF) &&
		(len(s) == 0 || s[0] == '\\') &&
		(len(s) < 2 || s[1] == 'u') &&
		(len(s) < 3 || s[2] == 'd' || s[2] == 'D') &&
		(len(s) < 4 || isLowSurrogateDigit(s[3])) &&
		(len(s) < 5 || isHex(s[4])) &&
		(len(s) < 6 || isHex(s[5]))
}

func isLowSurrogateDigit(c byte) bool {
	return c >= 'c' && c <= 'f' || c >= 'C' && c <= 'F'
}

func validHexDigits[T ~string | ~[]byte](s T) bool {
	for i := 0; i < len(s); i++ {
		if !isHex(s[i]) {
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}
