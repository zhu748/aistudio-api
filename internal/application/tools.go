package application

import (
	"maps"

	"aistudioapi/internal/domain"
)

// ToolResponseAssembler holds function calls until a terminal reason is known.
type ToolResponseAssembler struct {
	pending []domain.ResponsePart
	hasCall bool
	byID    map[string]int
	blocked bool
}

// NewToolResponseAssembler creates an assembler.
func NewToolResponseAssembler() *ToolResponseAssembler {
	return &ToolResponseAssembler{byID: map[string]int{}}
}

func isToolCallPart(p domain.ResponsePart) bool {
	return p.FunctionCall != nil || p.FunctionResponse != nil
}

func responsePartCallID(p domain.ResponsePart) string {
	if p.FunctionCall != nil {
		if id, _ := p.FunctionCall["id"].(string); id != "" {
			return id
		}
		if id, _ := p.FunctionCall["call_id"].(string); id != "" {
			return id
		}
	}
	if p.FunctionResponse != nil {
		if id, _ := p.FunctionResponse["id"].(string); id != "" {
			return id
		}
		if id, _ := p.FunctionResponse["call_id"].(string); id != "" {
			return id
		}
	}
	return ""
}

func stripCallFromResponsePart(p domain.ResponsePart) (domain.ResponsePart, bool) {
	cleaned := p
	cleaned.FunctionCall = nil
	cleaned.FunctionResponse = nil
	cleaned.ThoughtSignature = ""
	hasContent := cleaned.TextPresent || cleaned.Text != "" || cleaned.InlineData != nil || cleaned.FileData != nil ||
		cleaned.VideoMetadata != nil || cleaned.ExecutableCode != nil || cleaned.CodeExecutionResult != nil
	return cleaned, hasContent
}

// Feed passes leading visible parts through and buffers tool calls (and any subsequent
// parts behind them) in wire order until confirmed STOP.
func (a *ToolResponseAssembler) Feed(parts []domain.ResponsePart) []domain.ResponsePart {
	var out []domain.ResponsePart
	for _, p := range parts {
		if a.blocked && isToolCallPart(p) {
			if caption, ok := stripCallFromResponsePart(p); ok {
				p = caption
			} else {
				continue
			}
		}
		if isToolCallPart(p) {
			if a.byID == nil {
				a.byID = map[string]int{}
			}
			callID := responsePartCallID(p)
			if callID != "" {
				if idx, exists := a.byID[callID]; exists {
					a.pending[idx] = p
					continue
				}
				a.byID[callID] = len(a.pending)
			}
			a.hasCall = true
			a.pending = append(a.pending, p)
			continue
		}
		if a.hasCall {
			a.pending = append(a.pending, p)
			continue
		}
		out = append(out, p)
	}
	return out
}

// BlockTools drops pending calls and returns any safe plain-text captions.
func (a *ToolResponseAssembler) BlockTools() []domain.ResponsePart {
	a.blocked = true
	var safe []domain.ResponsePart
	for _, p := range a.pending {
		if isToolCallPart(p) {
			if caption, ok := stripCallFromResponsePart(p); ok {
				safe = append(safe, caption)
			}
			continue
		}
		safe = append(safe, p)
	}
	a.pending = nil
	a.hasCall = false
	a.byID = map[string]int{}
	return safe
}

// Finish returns held calls when the finish reason is STOP, or plain captions otherwise.
func (a *ToolResponseAssembler) Finish(finishReason int, finishSet bool) []domain.ResponsePart {
	if len(a.pending) == 0 {
		return nil
	}
	confirmed := !a.blocked && (!finishSet || finishReason == 1)
	if !confirmed {
		var safe []domain.ResponsePart
		for _, p := range a.pending {
			if isToolCallPart(p) {
				if caption, ok := stripCallFromResponsePart(p); ok {
					safe = append(safe, caption)
				}
				continue
			}
			safe = append(safe, p)
		}
		a.pending = nil
		a.hasCall = false
		a.byID = map[string]int{}
		return safe
	}
	out := a.pending
	a.pending = nil
	a.hasCall = false
	a.byID = map[string]int{}
	return out
}

// OutToolAssembler mirrors ToolResponseAssembler on encoded protocol OutPart slices
// so anti-truncation synthetic calls still stream live while real tool calls wait for STOP.
type OutToolAssembler struct {
	pending []OutPart
	hasCall bool
	byID    map[string]int
	blocked bool
}

// NewOutToolAssembler creates an OutPart assembler for streaming execution.
func NewOutToolAssembler() *OutToolAssembler {
	return &OutToolAssembler{byID: map[string]int{}}
}

func isOutToolPart(part map[string]any) bool {
	if part == nil {
		return false
	}
	return part["functionCall"] != nil || part["functionResponse"] != nil
}

func outPartCallID(part map[string]any) string {
	if fc := asMap(part["functionCall"]); fc != nil {
		if id, _ := fc["id"].(string); id != "" {
			return id
		}
		if id, _ := fc["call_id"].(string); id != "" {
			return id
		}
	}
	if fr := asMap(part["functionResponse"]); fr != nil {
		if id, _ := fr["id"].(string); id != "" {
			return id
		}
	}
	return ""
}

func stripCallFromOutPart(p OutPart) (OutPart, bool) {
	rest := maps.Clone(p.Part)
	if rest == nil {
		return OutPart{}, false
	}
	delete(rest, "functionCall")
	delete(rest, "functionResponse")
	delete(rest, "thoughtSignature")
	if len(rest) == 0 {
		return OutPart{}, false
	}
	return OutPart{Part: rest}, true
}

// Feed yields leading non-tool parts immediately and retains tool calls (plus trailing parts)
// in wire order until STOP confirmation.
func (a *OutToolAssembler) Feed(parts []OutPart) []OutPart {
	var out []OutPart
	for _, p := range parts {
		if len(p.Part) == 0 {
			continue
		}
		if a.blocked && isOutToolPart(p.Part) {
			if caption, ok := stripCallFromOutPart(p); ok {
				p = caption
			} else {
				continue
			}
		}
		if isOutToolPart(p.Part) {
			callID := outPartCallID(p.Part)
			if callID != "" {
				if idx, exists := a.byID[callID]; exists {
					a.pending[idx] = p
					continue
				}
				a.byID[callID] = len(a.pending)
			}
			a.hasCall = true
			a.pending = append(a.pending, p)
			continue
		}
		if a.hasCall {
			a.pending = append(a.pending, p)
			continue
		}
		out = append(out, p)
	}
	return out
}

// BlockTools drops pending calls and returns any safe non-call parts.
func (a *OutToolAssembler) BlockTools() []OutPart {
	a.blocked = true
	var safe []OutPart
	for _, p := range a.pending {
		if isOutToolPart(p.Part) {
			if caption, ok := stripCallFromOutPart(p); ok {
				safe = append(safe, caption)
			}
			continue
		}
		safe = append(safe, p)
	}
	a.pending = nil
	a.hasCall = false
	a.byID = map[string]int{}
	return safe
}

// Finish flushes pending parts when finishReason == STOP (or unset when no interruption),
// dropping unconfirmed tool calls otherwise.
func (a *OutToolAssembler) Finish(finishReason int, finishSet bool) []OutPart {
	if len(a.pending) == 0 {
		return nil
	}
	if a.blocked || (finishSet && finishReason != 1) {
		return a.BlockTools()
	}
	out := a.pending
	a.pending = nil
	a.hasCall = false
	a.byID = map[string]int{}
	return out
}
