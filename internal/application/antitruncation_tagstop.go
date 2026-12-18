package application

import (
	"regexp"
	"strings"

	"aistudioapi/internal/domain"
)

const (
	// DefaultStopTag is the default closing tag pair counted by TagStopper.
	DefaultStopTag = "tucao"
	// DefaultStopCount is the default outermost pair count before stopping.
	DefaultStopCount = 2
)

var (
	transportToolNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)
	stopTagPattern           = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.:-]{0,63}$`)
	exemptTagPattern         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.:~-]{0,63}$`)
)

// TagStopConfig controls optional custom tag stopping during anti-truncation.
type TagStopConfig struct {
	Enabled   bool   `json:"enabled"`
	Tag       string `json:"tag"`
	Count     int    `json:"count"`
	ExemptTag string `json:"exempt_tag"`
}

// DefaultTagStopConfig returns the disabled default rule matching the reference gateway.
func DefaultTagStopConfig() TagStopConfig {
	return TagStopConfig{
		Enabled:   false,
		Tag:       DefaultStopTag,
		Count:     DefaultStopCount,
		ExemptTag: "",
	}
}

// ValidateTransportToolName checks tool names accepted by both AI Studio and OpenAI transports.
func ValidateTransportToolName(name string) error {
	if name == "" {
		return nil
	}
	if !transportToolNamePattern.MatchString(name) {
		return domain.RequestError(400, "预设正文工具名须为 1–64 位英文字母、数字、下划线或连字符，并以字母或下划线开头。")
	}
	return nil
}

// ValidateTagStopRule validates a tag-stop configuration rule.
func ValidateTagStopRule(rule TagStopConfig) error {
	if !rule.Enabled && rule.Tag == "" && rule.Count == 0 && rule.ExemptTag == "" {
		return nil
	}
	if !stopTagPattern.MatchString(rule.Tag) || rule.Count < 1 {
		return domain.RequestError(400, "标签名须为 1–64 位字母、数字、下划线、点、冒号或连字符，以字母或下划线开头；次数须为正整数。")
	}
	if rule.ExemptTag != "" {
		if !exemptTagPattern.MatchString(rule.ExemptTag) || rule.ExemptTag == rule.Tag {
			return domain.RequestError(400, "豁免标签请填写与截停标签不同的标签名（最多 64 字符，可含 ~，不含尖括号）。")
		}
	}
	return nil
}

// TagStopper clips visible reply text after the Nth complete outermost <tag>...</tag>
// pair, ignoring pairs nested inside optional <exemptTag>...</exemptTag> blocks.
// Matching is exact, case-sensitive, attribute-free, and chunk-boundary independent.
type TagStopper struct {
	opening     string
	closing     string
	exemptOpen  string
	exemptClose string
	tokens      []string
	count       int

	exemptDepth int
	depth       int
	pairs       int
	tail        string
	channel     string // "tool" or "plain"
	matched     bool
}

// NewTagStopper constructs a TagStopper when cfg is enabled and valid.
func NewTagStopper(cfg TagStopConfig) *TagStopper {
	if !cfg.Enabled || ValidateTagStopRule(cfg) != nil {
		return nil
	}
	opening := "<" + cfg.Tag + ">"
	closing := "</" + cfg.Tag + ">"
	s := &TagStopper{
		opening: opening,
		closing: closing,
		count:   cfg.Count,
		tokens:  []string{opening, closing},
	}
	if cfg.ExemptTag != "" {
		s.exemptOpen = "<" + cfg.ExemptTag + ">"
		s.exemptClose = "</" + cfg.ExemptTag + ">"
		s.tokens = append(s.tokens, s.exemptOpen, s.exemptClose)
	}
	return s
}

// Marker returns the matched closing tag (e.g. "</tucao>"), or "" if not yet hit.
func (s *TagStopper) Marker() string {
	if s == nil || !s.matched {
		return ""
	}
	return s.closing
}

// Clip inspects text on the given channel ("tool" or "plain") and returns the
// prefix up to and including the matched closing tag. Subsequent calls return "".
func (s *TagStopper) Clip(text, kind string) string {
	if s == nil {
		return text
	}
	if s.matched {
		return ""
	}
	if text == "" {
		return text
	}
	if s.channel == "" {
		s.channel = kind
	}
	if s.channel != kind {
		return text
	}
	joined := s.tail + text
	previousLength := len(s.tail)
	s.tail = ""
	for i := strings.IndexByte(joined, '<'); i >= 0; {
		matchedToken := ""
		for _, tok := range s.tokens {
			if strings.HasPrefix(joined[i:], tok) {
				matchedToken = tok
				break
			}
		}
		if matchedToken == "" {
			partial := false
			rem := joined[i:]
			for _, tok := range s.tokens {
				if len(rem) < len(tok) && strings.HasPrefix(tok, rem) {
					partial = true
					break
				}
			}
			if partial {
				s.tail = rem
				break
			}
			next := strings.IndexByte(joined[i+1:], '<')
			if next < 0 {
				break
			}
			i += 1 + next
			continue
		}
		switch matchedToken {
		case s.exemptOpen:
			if s.exemptOpen != "" {
				s.exemptDepth++
			}
		case s.exemptClose:
			if s.exemptClose != "" && s.exemptDepth > 0 {
				s.exemptDepth--
			}
		case s.opening:
			if s.exemptDepth == 0 {
				s.depth++
			}
		case s.closing:
			if s.exemptDepth == 0 && s.depth > 0 {
				s.depth--
				if s.depth == 0 {
					s.pairs++
					if s.pairs == s.count {
						s.matched = true
						end := i + len(matchedToken) - previousLength
						if end < 0 {
							return ""
						}
						if end > len(text) {
							return text
						}
						return text[:end]
					}
				}
			}
		}
		i += len(matchedToken)
		if i >= len(joined) {
			break
		}
		next := strings.IndexByte(joined[i:], '<')
		if next < 0 {
			break
		}
		i += next
	}
	return text
}
