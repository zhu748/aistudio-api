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
		if i+6 > len(text) || !isHex4(text[i+2:i+6]) {
			i++
			continue
		}
		code := hexVal(text[i+2])<<12 | hexVal(text[i+3])<<8 | hexVal(text[i+4])<<4 | hexVal(text[i+5])
		if code >= 0xDC00 && code <= 0xDFFF {
			return fmt.Errorf("Invalid upstream JSON: unpaired Unicode surrogate")
		}
		if code >= 0xD800 && code <= 0xDBFF {
			// High surrogate must be immediately followed by a low surrogate escape.
			if i+12 <= len(text) && text[i+6] == '\\' && text[i+7] == 'u' && isHex4(text[i+8:i+12]) {
				low := hexVal(text[i+8])<<12 | hexVal(text[i+9])<<8 | hexVal(text[i+10])<<4 | hexVal(text[i+11])
				if low >= 0xDC00 && low <= 0xDFFF {
					i += 12
					continue
				}
			}
			if allowEOF && i+6 == len(text) {
				i += 6
				continue
			}
			if allowEOF {
				// Allow only a genuine truncated low-surrogate escape prefix at physical EOF.
				rest := text[i+6:]
				if isLowSurrogatePrefix(rest) {
					i = len(text)
					continue
				}
			}
			return fmt.Errorf("Invalid upstream JSON: unpaired Unicode surrogate")
		}
		i += 6
	}
	return nil
}

func isLowSurrogatePrefix[T ~string | ~[]byte](rest T) bool {
	if len(rest) == 0 || len(rest) >= 6 {
		return false
	}
	if rest[0] != '\\' {
		return false
	}
	if len(rest) >= 2 && rest[1] != 'u' {
		return false
	}
	if len(rest) >= 3 && rest[2] != 'd' && rest[2] != 'D' {
		return false
	}
	if len(rest) >= 4 {
		c := rest[3]
		if !((c >= 'c' && c <= 'f') || (c >= 'C' && c <= 'F')) {
			return false
		}
	}
	if len(rest) >= 5 {
		c := rest[4]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isHex4[T ~string | ~[]byte](s T) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return len(s) == 4
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return 0
}
