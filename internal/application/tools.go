package application

import (
	"aistudioapi/internal/domain"
)

// ToolResponseAssembler holds function calls until a terminal reason is known.
type ToolResponseAssembler struct {
	pending []domain.ResponsePart
	blocked bool
}

// NewToolResponseAssembler creates an assembler.
func NewToolResponseAssembler() *ToolResponseAssembler {
	return &ToolResponseAssembler{}
}

// Feed passes visible parts through and buffers function calls.
func (a *ToolResponseAssembler) Feed(parts []domain.ResponsePart) []domain.ResponsePart {
	var out []domain.ResponsePart
	for _, p := range parts {
		if p.FunctionCall != nil || p.FunctionResponse != nil {
			if !a.blocked {
				a.pending = append(a.pending, p)
			}
			continue
		}
		out = append(out, p)
	}
	return out
}

// BlockTools drops pending calls and stops buffering.
func (a *ToolResponseAssembler) BlockTools() []domain.ResponsePart {
	a.blocked = true
	a.pending = nil
	return nil
}

// Finish returns held calls when the finish reason is STOP.
func (a *ToolResponseAssembler) Finish(finishReason int, finishSet bool) []domain.ResponsePart {
	if a.blocked || len(a.pending) == 0 {
		return nil
	}
	if finishSet && finishReason != 1 {
		a.pending = nil
		return nil
	}
	out := a.pending
	a.pending = nil
	return out
}
