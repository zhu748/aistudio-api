package application

import (
	"maps"

	"aistudioapi/internal/wire"
)

// OutToolAssembler buffers real tool calls until STOP while anti-truncation
// synthetic calls still stream live.
type OutToolAssembler struct {
	pending []OutPart
	byID    map[outToolKey]int
	blocked bool
}

// NewOutToolAssembler creates an OutPart assembler for streaming execution.
func NewOutToolAssembler() *OutToolAssembler {
	return &OutToolAssembler{byID: make(map[outToolKey]int)}
}

func isOutToolPart(part map[string]any) bool {
	return part["functionCall"] != nil || part["functionResponse"] != nil
}

// A response may reference the call's ID. Coalesce only repeated updates
// to the same kind of part, never a call and the response to that call.
type outToolKey struct {
	kind string
	id   string
}

func outPartKey(part map[string]any) outToolKey {
	if fc := asMap(part["functionCall"]); fc != nil {
		for _, field := range [...]string{"id", "call_id"} {
			if id, _ := fc[field].(string); id != "" {
				return outToolKey{"functionCall", id}
			}
		}
	}
	if id, _ := pickMap(part, "functionResponse")["id"].(string); id != "" {
		return outToolKey{"functionResponse", id}
	}
	return outToolKey{}
}

func stripCallFromOutPart(p OutPart) (OutPart, bool) {
	rest := maps.Clone(p.Part)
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
			key := outPartKey(p.Part)
			if key.id != "" {
				if idx, exists := a.byID[key]; exists {
					a.pending[idx] = p
					continue
				}
				a.byID[key] = len(a.pending)
			}
			a.pending = append(a.pending, p)
			continue
		}
		if len(a.pending) > 0 {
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
	clear(a.byID)
	return safe
}

// Finish flushes pending parts when finishReason == STOP (or unset when no interruption),
// dropping unconfirmed tool calls otherwise.
func (a *OutToolAssembler) Finish(finishReason int, finishSet bool) []OutPart {
	if len(a.pending) == 0 {
		return nil
	}
	if a.blocked || (finishSet && finishReason != wire.FinishStop) {
		return a.BlockTools()
	}
	out := a.pending
	a.pending = nil
	clear(a.byID)
	return out
}
