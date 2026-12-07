// Package signatures: per-request thoughtSignature observability, ported from
// the Python signature_trace module. Every signature is summarized as an
// 8-hex-char SHA-256 fingerprint plus length and a short prefix, so operators
// can trace the same signature across turns without persisting raw secrets.
package signatures

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/wire"
)

const (
	maxTraceItems    = 32
	maxFingerprints  = 16
	maxReasons       = 16
	unknownModelName = "未识别模型"
)

// CanonicalSignatureText normalizes valid Base64 signatures so equivalent
// encodings share one fingerprint.
func CanonicalSignatureText(signature string) string {
	if signature == SkipThoughtSignature {
		return SkipThoughtSignature
	}
	cleaned := strings.Join(strings.Fields(signature), "")
	if cleaned == "" {
		return ""
	}
	standard := strings.ReplaceAll(strings.ReplaceAll(cleaned, "-", "+"), "_", "/")
	if pad := (4 - len(standard)%4) % 4; pad > 0 {
		standard += strings.Repeat("=", pad)
	}
	return standard
}

// SignatureFingerprint returns an 8-char hex fingerprint ("SKIP" for the
// sentinel, "" for empty).
func SignatureFingerprint(signature string) string {
	if signature == "" {
		return ""
	}
	if signature == SkipThoughtSignature {
		return "SKIP"
	}
	sum := sha256.Sum256([]byte(CanonicalSignatureText(signature)))
	return hex.EncodeToString(sum[:])[:8]
}

// SignatureHead returns a short prefix preview.
func SignatureHead(signature string) string {
	if signature == "" || signature == SkipThoughtSignature {
		if signature == SkipThoughtSignature {
			return "SKIP"
		}
		return ""
	}
	if len(signature) > 12 {
		return signature[:12]
	}
	return signature
}

// ClassifySignature sorts a candidate into missing / skip_sentinel / real /
// invalid.
func ClassifySignature(signature string) string {
	if signature == "" {
		return "missing"
	}
	if signature == SkipThoughtSignature {
		return "skip_sentinel"
	}
	if ValidThoughtSignature(signature) {
		return "real"
	}
	return "invalid"
}

func addUnique(target []string, value string, limit int) []string {
	if value == "" || limit <= 0 {
		return target
	}
	for _, existing := range target {
		if existing == value {
			return target
		}
	}
	if len(target) >= limit {
		return target
	}
	return append(target, value)
}

// TraceItem is one notable signature observation.
type TraceItem struct {
	Carrier   string `json:"carrier,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Len       int    `json:"len,omitempty"`
	Fp        string `json:"fp,omitempty"`
	Head      string `json:"head,omitempty"`
	Source    string `json:"source,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	CallName  string `json:"call_name,omitempty"`
	TurnIndex int    `json:"turn_index,omitempty"`
	LeadCall  *bool  `json:"lead_call,omitempty"`
	Note      string `json:"note,omitempty"`
}

// ReplayItem is one model-turn replay decision.
type ReplayItem struct {
	TurnIndex        int    `json:"turn_index"`
	Action           string `json:"action"`
	FcCount          int    `json:"fc_count"`
	RestoredSigs     int    `json:"restored_sigs"`
	Reason           string `json:"reason,omitempty"`
	ContinuationUsed bool   `json:"continuation_reused,omitempty"`
}

// Trace is the compact per-request signature diagnostic trace. It is safe
// for concurrent use.
type Trace struct {
	mu        sync.Mutex
	Protocol  string
	Attempt   int
	RequestID string
	Model     string
	AccountID string

	// Stage 1: client_in
	ClientModelTurns         int
	ClientFCTotal            int
	ClientFCSigned           int
	ClientFCSkip             int
	ClientFCMissing          int
	ClientFCUnsignedLeadTurn int
	lastFCTurn               int
	hasLastFCTurn            bool
	ClientThoughtTotal       int
	ClientThoughtSigned      int
	ClientTailSigned         int
	ClientOtherSigned        int
	ClientDropped            int
	ClientOrphanResults      int
	ClientSources            []string
	ClientInItems            []TraceItem

	// Stage 2: replay (per attempt)
	WarmHits         int
	ColdHits         int
	SkipFills        int
	Misses           int
	Conflicts        int
	ContinuationUsed bool
	MissReasons      []string
	ReplayItems      []ReplayItem

	// Stage 3: upstream_out (per attempt)
	UpstreamOutReal            int
	UpstreamOutSkip            int
	UpstreamOutFCTotal         int
	UpstreamOutFCUnsigned      int
	UpstreamOutTurnsUnsignedLd int
	UpstreamOutContinuation    bool
	UpstreamOutFps             []string
	UpstreamOutItems           []TraceItem

	// Stage 4: upstream_in (per attempt)
	UpstreamInTotal     int
	UpstreamInByCarrier map[string]int
	CachedWarm          bool
	CachedCold          bool
	CacheStatus         string
	CacheNote           string
	UpstreamInFps       []string
	UpstreamInItems     []TraceItem

	// Stage 5: client_out
	ClientOutTotal       int
	ClientOutCarriers    []string
	ClientOutDropped     int
	ClientOutDropReasons []string
	ClientOutFps         []string
	ClientOutItems       []TraceItem

	inboundLogged  bool
	outboundLogged bool
	inboundSources map[any]string
}

// NewTrace creates a trace bound to a protocol label.
func NewTrace(protocol string) *Trace {
	if protocol == "" {
		protocol = "gemini"
	}
	return &Trace{
		Protocol:            protocol,
		UpstreamInByCarrier: map[string]int{},
		inboundSources:      map[any]string{},
	}
}

// ResetAttempt moves to the next attempt, clearing per-attempt fields while
// keeping client_in.
func (t *Trace) ResetAttempt() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Attempt++
	t.WarmHits, t.ColdHits, t.SkipFills, t.Misses, t.Conflicts = 0, 0, 0, 0, 0
	t.ContinuationUsed = false
	t.MissReasons = t.MissReasons[:0]
	t.ReplayItems = t.ReplayItems[:0]
	t.UpstreamOutReal, t.UpstreamOutSkip, t.UpstreamOutFCTotal = 0, 0, 0
	t.UpstreamOutFCUnsigned, t.UpstreamOutTurnsUnsignedLd = 0, 0
	t.UpstreamOutContinuation = false
	t.UpstreamOutFps = t.UpstreamOutFps[:0]
	t.UpstreamOutItems = t.UpstreamOutItems[:0]
	t.UpstreamInTotal = 0
	t.UpstreamInByCarrier = map[string]int{}
	t.CachedWarm, t.CachedCold = false, false
	t.CacheStatus, t.CacheNote = "", ""
	t.UpstreamInFps = t.UpstreamInFps[:0]
	t.UpstreamInItems = t.UpstreamInItems[:0]
	t.ClientOutTotal = 0
	t.ClientOutCarriers = t.ClientOutCarriers[:0]
	t.ClientOutDropped = 0
	t.ClientOutDropReasons = t.ClientOutDropReasons[:0]
	t.ClientOutFps = t.ClientOutFps[:0]
	t.ClientOutItems = t.ClientOutItems[:0]
	t.inboundLogged = false
}

// ResetUpstreamIn clears the upstream response stage when replaying a
// prepared request.
func (t *Trace) ResetUpstreamIn() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.UpstreamInTotal = 0
	t.UpstreamInByCarrier = map[string]int{}
	t.CachedWarm, t.CachedCold = false, false
	t.CacheStatus, t.CacheNote = "", ""
	t.UpstreamInFps = t.UpstreamInFps[:0]
	t.UpstreamInItems = t.UpstreamInItems[:0]
}

func (t *Trace) appendItem(items []TraceItem, item TraceItem) []TraceItem {
	if len(items) < maxTraceItems {
		return append(items, item)
	}
	return items
}

func partCarrier(hasFC, hasFR, hasInline, hasCode, isThought bool, text string) string {
	switch {
	case hasFC:
		return "function_call"
	case hasFR:
		return "function_response"
	case hasInline:
		return "inline_data"
	case hasCode:
		return "code"
	case isThought:
		return "thought"
	case text == "":
		return "tail_empty"
	default:
		return "text"
	}
}

func (t *Trace) defaultInboundSourceLocked() string {
	if t.Protocol == "" || t.Protocol == "gemini" {
		return "client_native"
	}
	return "client_" + t.Protocol
}

// TagInboundSource remembers the latest nonempty origin label for a specific inbound part.
func (t *Trace) TagInboundSource(part any, source string) {
	if part == nil || source == "" {
		return
	}
	typ := reflect.TypeOf(part)
	if typ == nil || !typ.Comparable() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inboundSources == nil {
		t.inboundSources = map[any]string{}
	}
	t.inboundSources[part] = source
}

// LookupInboundSource returns the tagged origin label for part, or the default protocol source.
func (t *Trace) LookupInboundSource(part any) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lookupInboundSourceLocked(part)
}

func (t *Trace) lookupInboundSourceLocked(part any) string {
	if part != nil && len(t.inboundSources) > 0 {
		if typ := reflect.TypeOf(part); typ != nil && typ.Comparable() {
			if source, ok := t.inboundSources[part]; ok && source != "" {
				return source
			}
		}
	}
	return t.defaultInboundSourceLocked()
}

// ClearInboundSources releases tagged inbound part references while keeping summary counters.
func (t *Trace) ClearInboundSources() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inboundSources != nil {
		clear(t.inboundSources)
	}
}

// RecordClientDrop records one dropped invalid or foreign inbound signature.
func (t *Trace) RecordClientDrop(carrier, rawSignature, source, callID, note string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ClientDropped++
	kind := "invalid"
	if rawSignature != "" {
		kind = ClassifySignature(rawSignature)
	}
	if len(t.ClientInItems) < maxTraceItems {
		t.ClientInItems = t.appendItem(t.ClientInItems, TraceItem{
			Carrier: carrier, Kind: kind, Len: len(rawSignature),
			Fp: SignatureFingerprint(rawSignature), Head: SignatureHead(rawSignature),
			Source: source, CallID: callID, Note: note,
		})
	}
}

// RecordClientOrphanResult records a client tool_result without a matching tool_use.
func (t *Trace) RecordClientOrphanResult(callID, callName string, payloadChars int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ClientOrphanResults++
	if len(t.ClientInItems) < maxTraceItems {
		t.ClientInItems = t.appendItem(t.ClientInItems, TraceItem{
			Carrier:  "tool_result",
			Kind:     "orphan",
			CallID:   callID,
			CallName: callName,
			Note:     "无对应 tool_use，已转为文本 " + strconv.Itoa(payloadChars) + " 字",
		})
	}
}

// RecordClientPart records one inbound part observed on the request.
func (t *Trace) RecordClientPart(carrier, rawSignature, source, callID, callName string, turnIndex int, strippedNote string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	kind := ClassifySignature(rawSignature)
	leadCall := (*bool)(nil)
	if carrier == "function_call" {
		lead := !t.hasLastFCTurn || t.lastFCTurn != turnIndex
		if lead {
			t.lastFCTurn = turnIndex
			t.hasLastFCTurn = true
		}
		leadCall = &lead
		if lead && (kind == "missing" || kind == "invalid" || strippedNote != "") {
			t.ClientFCUnsignedLeadTurn++
		}
		t.ClientFCTotal++
		switch {
		case kind == "real" && strippedNote == "":
			t.ClientFCSigned++
			t.ClientSources = addUnique(t.ClientSources, source, maxReasons)
		case kind == "skip_sentinel" && strippedNote == "":
			t.ClientFCSkip++
			t.ClientSources = addUnique(t.ClientSources, source, maxReasons)
		case kind == "invalid" || strippedNote != "":
			t.ClientFCMissing++
			t.ClientDropped++
		default:
			t.ClientFCMissing++
		}
	} else if carrier == "thought" {
		t.ClientThoughtTotal++
		if kind == "real" && strippedNote == "" {
			t.ClientThoughtSigned++
			t.ClientSources = addUnique(t.ClientSources, source, maxReasons)
		} else if kind == "invalid" || (rawSignature != "" && strippedNote != "") {
			t.ClientDropped++
		}
	} else if carrier == "tail_empty" {
		if (kind == "real" || kind == "skip_sentinel") && strippedNote == "" {
			t.ClientTailSigned++
			t.ClientSources = addUnique(t.ClientSources, source, maxReasons)
		} else if kind == "invalid" || (rawSignature != "" && strippedNote != "") {
			t.ClientDropped++
		}
	} else if (kind == "real" || kind == "skip_sentinel") && strippedNote == "" {
		t.ClientOtherSigned++
		t.ClientSources = addUnique(t.ClientSources, source, maxReasons)
	} else if kind == "invalid" || (rawSignature != "" && strippedNote != "") {
		t.ClientDropped++
	}

	shouldRecord := carrier == "function_call" || kind != "missing" || strippedNote != "" ||
		(carrier == "thought" && t.ClientThoughtTotal <= 4)
	if shouldRecord {
		note := strippedNote
		if note == "" && kind == "invalid" {
			note = "invalid_base64"
		}
		t.ClientInItems = t.appendItem(t.ClientInItems, TraceItem{
			Carrier: carrier, Kind: kind, Len: len(rawSignature),
			Fp: SignatureFingerprint(rawSignature), Head: SignatureHead(rawSignature),
			Source: source, CallID: callID, CallName: callName,
			TurnIndex: turnIndex, LeadCall: leadCall, Note: note,
		})
	}
}

// RecordClientContents summarizes the client-echoed wire contents (stage 1).
func (t *Trace) RecordClientContents(contents []*wire.Content) {
	t.mu.Lock()
	defer t.mu.Unlock()
	turnIndex := 0
	inModelTurn := false
	seenFCInTurn := false
	for _, content := range contents {
		if content == nil {
			continue
		}
		if content.Role != "model" {
			inModelTurn = false
			seenFCInTurn = false
			continue
		}
		if !inModelTurn {
			turnIndex++
			inModelTurn = true
			seenFCInTurn = false
			t.ClientModelTurns++
		}
		for _, part := range content.Parts {
			if part == nil {
				continue
			}
			source := t.lookupInboundSourceLocked(part)
			carrier := "text"
			if part.FunctionCall != nil {
				carrier = "function_call"
			} else if part.FunctionResponse != nil {
				carrier = "function_response"
			} else if part.InlineData != nil {
				carrier = "inline_data"
			} else if part.ExecutableCode != nil || part.CodeExecutionResult != nil {
				carrier = "code"
			} else if part.Thought {
				carrier = "thought"
			} else if partTextText(part) == "" {
				carrier = "tail_empty"
			}
			callName, callID := "", ""
			leadCall := false
			if part.FunctionCall != nil {
				if !seenFCInTurn {
					leadCall = true
					seenFCInTurn = true
				}
				if len(part.FunctionCall) > 0 {
					callName = strValue(part.FunctionCall[0])
				}
				if len(part.FunctionCall) > 2 {
					callID = strValue(part.FunctionCall[2])
				}
			}
			sig := part.ThoughtSignature
			kind := ClassifySignature(sig)
			switch carrier {
			case "function_call":
				t.ClientFCTotal++
				switch kind {
				case "real":
					t.ClientFCSigned++
				case "skip_sentinel":
					t.ClientFCSkip++
				default:
					t.ClientFCMissing++
					if leadCall {
						t.ClientFCUnsignedLeadTurn++
					}
					if kind == "invalid" {
						t.ClientDropped++
					}
				}
			case "thought":
				t.ClientThoughtTotal++
				if kind == "real" {
					t.ClientThoughtSigned++
				} else if kind == "invalid" {
					t.ClientDropped++
				}
			case "tail_empty":
				if kind == "real" {
					t.ClientTailSigned++
				} else if kind == "invalid" {
					t.ClientDropped++
				}
			default:
				if kind == "real" {
					t.ClientOtherSigned++
				} else if kind == "invalid" {
					t.ClientDropped++
				}
			}
			if kind == "real" || kind == "skip_sentinel" {
				t.ClientSources = addUnique(t.ClientSources, source, maxReasons)
			}
			if carrier == "function_call" || kind != "missing" || (carrier == "thought" && t.ClientThoughtTotal <= 4) {
				note := ""
				if kind == "invalid" {
					note = "invalid_base64"
				}
				var leadPtr *bool
				if carrier == "function_call" {
					v := leadCall
					leadPtr = &v
				}
				t.ClientInItems = t.appendItem(t.ClientInItems, TraceItem{
					Carrier: carrier, Kind: kind, Len: len(sig),
					Fp: SignatureFingerprint(sig), Head: SignatureHead(sig),
					Source: source, CallID: callID, CallName: callName,
					TurnIndex: turnIndex, LeadCall: leadPtr, Note: note,
				})
			}
		}
	}
}

// RecordReplayTurn records one replay decision (stage 2).
func (t *Trace) RecordReplayTurn(turnIndex int, action, reason string, fcCount, restoredSigs int, tokenReused bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch action {
	case "warm_hit":
		t.WarmHits++
	case "cold_hit":
		t.ColdHits++
	case "skip_fill":
		if fcCount > 0 {
			if restoredSigs > 1 {
				t.SkipFills += restoredSigs
			} else {
				t.SkipFills++
			}
		} else {
			t.Misses++
		}
	case "conflict":
		t.Conflicts++
	case "miss":
		t.Misses++
	}
	if tokenReused {
		t.ContinuationUsed = true
	}
	t.MissReasons = addUnique(t.MissReasons, reason, maxReasons)
	if len(t.ReplayItems) < maxTraceItems {
		item := ReplayItem{
			TurnIndex: turnIndex, Action: action, FcCount: fcCount,
			RestoredSigs: restoredSigs, Reason: reason, ContinuationUsed: tokenReused,
		}
		t.ReplayItems = append(t.ReplayItems, item)
	}
}

// RecordUpstreamOut summarizes what entered the wire (stage 3).
func (t *Trace) RecordUpstreamOut(contents []*wire.Content, continuationSent bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.UpstreamOutContinuation = continuationSent
	modelTurn := 0
	inModelTurn := false
	leadFCSeen := false
	for _, content := range contents {
		if content.Role != "model" {
			inModelTurn = false
			continue
		}
		if !inModelTurn {
			modelTurn++
			leadFCSeen = false
			inModelTurn = true
		}
		for _, part := range content.Parts {
			sig := part.ThoughtSignature
			kind := ClassifySignature(sig)
			hasFC := part.FunctionCall != nil
			leadCall := (*bool)(nil)
			if hasFC && !leadFCSeen {
				v := true
				leadCall = &v
				leadFCSeen = true
				if kind == "missing" {
					t.UpstreamOutTurnsUnsignedLd++
				}
			}
			carrier := partCarrier(hasFC, part.FunctionResponse != nil, part.InlineData != nil,
				part.ExecutableCode != nil || part.CodeExecutionResult != nil, part.Thought, partTextText(part))
			callName, callID := "", ""
			if hasFC {
				if len(part.FunctionCall) > 0 {
					callName = strValue(part.FunctionCall[0])
				}
				if len(part.FunctionCall) > 2 {
					callID = strValue(part.FunctionCall[2])
				}
			}
			if hasFC {
				t.UpstreamOutFCTotal++
				if kind == "missing" {
					t.UpstreamOutFCUnsigned++
				}
			}
			switch kind {
			case "real":
				t.UpstreamOutReal++
				t.UpstreamOutFps = addUnique(t.UpstreamOutFps, SignatureFingerprint(sig), maxFingerprints)
			case "skip_sentinel":
				t.UpstreamOutSkip++
			}
			if hasFC || kind != "missing" {
				source := "outbound_wire"
				if part.RawWire != nil {
					source = "warm_cache"
				} else if kind == "skip_sentinel" {
					source = "skip_fallback"
				}
				t.UpstreamOutItems = t.appendItem(t.UpstreamOutItems, TraceItem{
					Carrier: carrier, Kind: kind, Len: len(sig),
					Fp: SignatureFingerprint(sig), Head: SignatureHead(sig),
					Source: source, CallID: callID, CallName: callName,
					TurnIndex: modelTurn, LeadCall: leadCall,
				})
			}
		}
	}
}

// RecordUpstreamInParts summarizes the upstream response (stage 4).
func (t *Trace) RecordUpstreamInParts(parts []domain.ResponsePart) {
	t.mu.Lock()
	empty := t.UpstreamInTotal == 0
	for _, part := range parts {
		sig := part.ThoughtSignature
		if sig == "" {
			continue
		}
		kind := ClassifySignature(sig)
		carrier := partCarrier(part.FunctionCall != nil, part.FunctionResponse != nil,
			part.InlineData != nil, part.ExecutableCode != nil || part.CodeExecutionResult != nil,
			part.Thought, part.Text)
		t.UpstreamInTotal++
		t.UpstreamInByCarrier[carrier]++
		fp := SignatureFingerprint(sig)
		t.UpstreamInFps = addUnique(t.UpstreamInFps, fp, maxFingerprints)
		callName, callID := "", ""
		if part.FunctionCall != nil {
			callName = strValue(part.FunctionCall["name"])
			callID = strValue(part.FunctionCall["call_id"])
		}
		t.UpstreamInItems = t.appendItem(t.UpstreamInItems, TraceItem{
			Carrier: carrier, Kind: kind, Len: len(sig),
			Fp: fp, Head: SignatureHead(sig), Source: "upstream_wire",
			CallID: callID, CallName: callName,
		})
	}
	if !empty || t.UpstreamInTotal == 0 {
		t.mu.Unlock()
		return
	}
	reqID, model, accountID := t.RequestID, t.Model, t.AccountID
	meta := map[string]any{
		"direction": "inbound", "protocol": t.Protocol, "attempt": t.Attempt,
		"upstream_total": t.UpstreamInTotal, "fingerprints": append([]string(nil), t.UpstreamInFps...),
	}
	t.mu.Unlock()
	logging.WithMeta("INFO", "thought_signature", reqID, model, accountID, "inbound", meta, "[thoughtSignature][入站] 首次收到上游思维签名")
}

// RecordClientOutParts records signature-bearing parts staged for delivery to
// the client (stage 5), plus any dropped by the anti-truncation restore.
func (t *Trace) RecordClientOutParts(parts []domain.ResponsePart) {
	for _, part := range parts {
		sig := part.ThoughtSignature
		if sig == "" {
			continue
		}
		carrier := partCarrier(part.FunctionCall != nil, part.FunctionResponse != nil,
			part.InlineData != nil, part.ExecutableCode != nil || part.CodeExecutionResult != nil,
			part.Thought, part.Text)
		wireField := "thoughtSignature"
		switch carrier {
		case "function_call":
			wireField = "tool_calls.thought_signature"
		case "thought":
			wireField = "thinking.thought_signature"
		case "inline_data":
			wireField = "inlineData.thought_signature"
		}
		callID, callName := "", ""
		if part.FunctionCall != nil {
			callName = strValue(part.FunctionCall["name"])
			callID = strValue(part.FunctionCall["call_id"])
		}
		t.RecordClientOutSig(carrier, wireField, sig, callID, callName)
	}
}

// RecordCacheStore records the warm/cold store outcome (stage 4).
func (t *Trace) RecordCacheStore(cachedWarm, cachedCold bool, status, note string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.CachedWarm = cachedWarm
	t.CachedCold = cachedCold
	t.CacheStatus = status
	if note != "" {
		t.CacheNote = note
	}
}

// RecordClientOutSig records a signature emitted to the client (stage 5).
func (t *Trace) RecordClientOutSig(carrier, wireField, signature, callID, callName string) {
	if signature == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ClientOutTotal++
	t.ClientOutCarriers = addUnique(t.ClientOutCarriers, wireField, maxReasons)
	fp := SignatureFingerprint(signature)
	t.ClientOutFps = addUnique(t.ClientOutFps, fp, maxFingerprints)
	t.ClientOutItems = t.appendItem(t.ClientOutItems, TraceItem{
		Carrier: carrier, Kind: ClassifySignature(signature), Len: len(signature),
		Fp: fp, Head: SignatureHead(signature), Source: wireField,
		CallID: callID, CallName: callName,
	})
}

// RecordClientOutDrop records a signature dropped before delivery.
func (t *Trace) RecordClientOutDrop(carrier, signature, reason, callID, callName string) {
	if signature == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ClientOutDropped++
	t.ClientOutDropReasons = addUnique(t.ClientOutDropReasons, reason, maxReasons)
	t.ClientOutItems = t.appendItem(t.ClientOutItems, TraceItem{
		Carrier: carrier, Kind: ClassifySignature(signature), Len: len(signature),
		Fp: SignatureFingerprint(signature), Head: SignatureHead(signature),
		Source: "dropped", CallID: callID, CallName: callName, Note: reason,
	})
}

// HasData reports whether any signature lifecycle data was recorded.
func (t *Trace) HasData() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.outboundLogged || len(t.ClientInItems) > 0 || len(t.ReplayItems) > 0 || t.UpstreamInTotal > 0 ||
		len(t.ClientOutItems) > 0 || t.UpstreamOutReal > 0 || t.UpstreamOutSkip > 0 ||
		t.ClientOrphanResults > 0 || t.ClientDropped > 0
}

// ToDict serializes into a redaction-safe map for history persistence.
func (t *Trace) ToDict() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	inItems := make([]TraceItem, len(t.ClientInItems))
	copy(inItems, t.ClientInItems)
	outItems := make([]ReplayItem, len(t.ReplayItems))
	copy(outItems, t.ReplayItems)
	upOut := make([]TraceItem, len(t.UpstreamOutItems))
	copy(upOut, t.UpstreamOutItems)
	upIn := make([]TraceItem, len(t.UpstreamInItems))
	copy(upIn, t.UpstreamInItems)
	clientOut := make([]TraceItem, len(t.ClientOutItems))
	copy(clientOut, t.ClientOutItems)
	byCarrier := map[string]int{}
	for k, v := range t.UpstreamInByCarrier {
		byCarrier[k] = v
	}
	return map[string]any{
		"protocol": t.Protocol,
		"attempt":  t.Attempt,
		"client_in": map[string]any{
			"model_turns": t.ClientModelTurns, "fc_total": t.ClientFCTotal,
			"fc_signed": t.ClientFCSigned, "fc_skip": t.ClientFCSkip,
			"fc_missing": t.ClientFCMissing, "fc_unsigned_lead_turns": t.ClientFCUnsignedLeadTurn,
			"thought_total": t.ClientThoughtTotal, "thought_signed": t.ClientThoughtSigned,
			"tail_signed": t.ClientTailSigned, "other_signed": t.ClientOtherSigned,
			"dropped": t.ClientDropped, "orphan_results": t.ClientOrphanResults,
			"sources": append([]string{}, t.ClientSources...), "items": inItems,
		},
		"replay": map[string]any{
			"warm_hits": t.WarmHits, "cold_hits": t.ColdHits, "skip_fills": t.SkipFills,
			"misses": t.Misses, "conflicts": t.Conflicts,
			"continuation_reused": t.ContinuationUsed,
			"miss_reasons":        append([]string{}, t.MissReasons...), "items": outItems,
		},
		"upstream_out": map[string]any{
			"real_sigs": t.UpstreamOutReal, "skip_sigs": t.UpstreamOutSkip,
			"fc_total": t.UpstreamOutFCTotal, "fc_unsigned": t.UpstreamOutFCUnsigned,
			"fc_unsigned_lead_turns": t.UpstreamOutTurnsUnsignedLd,
			"continuation_sent":      t.UpstreamOutContinuation,
			"fingerprints":           append([]string{}, t.UpstreamOutFps...), "items": upOut,
		},
		"upstream_in": map[string]any{
			"total_sigs": t.UpstreamInTotal, "by_carrier": byCarrier,
			"cached_warm": t.CachedWarm, "cached_cold": t.CachedCold,
			"cache_status": t.CacheStatus, "cache_note": t.CacheNote,
			"fingerprints": append([]string{}, t.UpstreamInFps...), "items": upIn,
		},
		"client_out": map[string]any{
			"total_sigs": t.ClientOutTotal, "carriers": append([]string{}, t.ClientOutCarriers...),
			"dropped": t.ClientOutDropped, "drop_reasons": append([]string{}, t.ClientOutDropReasons...),
			"fingerprints": append([]string{}, t.ClientOutFps...), "items": clientOut,
		},
	}
}

// SetContext binds request/model/account identifiers for structured log emission.
func (t *Trace) SetContext(requestID, model, accountID string) {
	t.mu.Lock()
	t.RequestID = requestID
	t.Model = model
	t.AccountID = accountID
	t.mu.Unlock()
}

// EmitReceivedLog signals that tracing is active before signing or upstream I/O.
func (t *Trace) EmitReceivedLog() {
	t.mu.Lock()
	reqID, model, protocol := t.RequestID, t.Model, t.Protocol
	t.mu.Unlock()
	logging.WithMeta("INFO", "thought_signature", reqID, model, "", "received", nil, "[thoughtSignature][接收] 协议=%s · 已开始追踪", protocol)
}

// EmitOutboundLog writes the outbound summary log line.
func (t *Trace) EmitOutboundLog() {
	t.mu.Lock()
	t.outboundLogged = true
	hasWarn := t.UpstreamOutTurnsUnsignedLd > 0 || t.Conflicts > 0 || t.ClientDropped > 0
	status := "ok"
	if hasWarn {
		status = "warn"
	} else if t.SkipFills > 0 {
		status = "fallback"
	}
	fpText := "无"
	if len(t.UpstreamOutFps) > 0 {
		limit := 6
		if len(t.UpstreamOutFps) < limit {
			limit = len(t.UpstreamOutFps)
		}
		fpText = strings.Join(t.UpstreamOutFps[:limit], ",")
	}
	clientPart := "首轮无历史"
	if t.ClientModelTurns > 0 {
		clientPart = strings.TrimSpace(strings.Join([]string{
			"历史轮=", strconv.Itoa(t.ClientModelTurns), " FC=", strconv.Itoa(t.ClientFCSigned), "/", strconv.Itoa(t.ClientFCTotal),
			" 首FC无可用签名轮=", strconv.Itoa(t.ClientFCUnsignedLeadTurn),
			" thought=", strconv.Itoa(t.ClientThoughtSigned), "/", strconv.Itoa(t.ClientThoughtTotal),
		}, ""))
	}
	replayPart := strings.Join([]string{
		"温命中=", strconv.Itoa(t.WarmHits), " 冷命中=", strconv.Itoa(t.ColdHits), " SKIP补填=", strconv.Itoa(t.SkipFills),
	}, " ")
	if t.Conflicts > 0 {
		replayPart += " 冲突=" + strconv.Itoa(t.Conflicts)
	}
	upstreamPart := strings.Join([]string{
		"签名=", strconv.Itoa(t.UpstreamOutReal), "(fp:" + fpText + ")", " SKIP=", strconv.Itoa(t.UpstreamOutSkip),
		" 未签FC=", strconv.Itoa(t.UpstreamOutFCUnsigned),
		" 发送续传=", boolText(t.UpstreamOutContinuation),
	}, " ")
	message := "[thoughtSignature][出站][" + status + "] 协议=" + t.Protocol + " | 客户端回传: " + clientPart +
		" | 恢复: " + replayPart + " | 发往上游: " + upstreamPart
	sigMeta := map[string]any{
		"direction":                 "outbound",
		"protocol":                  t.Protocol,
		"status":                    status,
		"attempt":                   t.Attempt,
		"client_model_turns":        t.ClientModelTurns,
		"client_fc_total":           t.ClientFCTotal,
		"client_fc_signed":          t.ClientFCSigned,
		"client_fc_missing":         t.ClientFCMissing,
		"client_fc_unsigned_lead":   t.ClientFCUnsignedLeadTurn,
		"client_thought_signed":     t.ClientThoughtSigned,
		"client_tail_signed":        t.ClientTailSigned,
		"client_dropped":            t.ClientDropped,
		"client_sources":            append([]string(nil), t.ClientSources...),
		"warm_hits":                 t.WarmHits,
		"cold_hits":                 t.ColdHits,
		"skip_fills":                t.SkipFills,
		"conflicts":                 t.Conflicts,
		"misses":                    t.Misses,
		"continuation_reused":       t.ContinuationUsed,
		"continuation_sent":         t.UpstreamOutContinuation,
		"upstream_real":             t.UpstreamOutReal,
		"upstream_skip":             t.UpstreamOutSkip,
		"upstream_fc_unsigned":      t.UpstreamOutFCUnsigned,
		"upstream_fc_unsigned_lead": t.UpstreamOutTurnsUnsignedLd,
		"fingerprints":              append([]string(nil), t.UpstreamOutFps...),
	}
	level := "INFO"
	if hasWarn {
		level = "WARNING"
	}
	reqID, model, accountID := t.RequestID, t.Model, t.AccountID
	t.mu.Unlock()
	logging.WithMeta(level, "thought_signature", reqID, model, accountID, "outbound", sigMeta, "%s", message)
}

// EmitInboundLog writes the inbound summary log line once.
func (t *Trace) EmitInboundLog() {
	t.mu.Lock()
	if t.inboundLogged {
		t.mu.Unlock()
		return
	}
	t.inboundLogged = true
	status := "ok"
	if t.UpstreamInTotal > 0 && t.ClientOutTotal == 0 {
		status = "dropped"
	} else if t.ClientOutDropped > 0 {
		status = "partial"
	}
	carrierSummary := "无"
	byCarrier := map[string]int{}
	if len(t.UpstreamInByCarrier) > 0 {
		parts := make([]string, 0, len(t.UpstreamInByCarrier))
		for k, v := range t.UpstreamInByCarrier {
			byCarrier[k] = v
			parts = append(parts, k+":"+strconv.Itoa(v))
		}
		carrierSummary = strings.Join(parts, ", ")
	}
	message := "[thoughtSignature][入站][" + status + "] 协议=" + t.Protocol + " | 上游返回: " + strconv.Itoa(t.UpstreamInTotal) +
		"(" + carrierSummary + ") | 缓存[温=" + boolText(t.CachedWarm) + ",冷=" + boolText(t.CachedCold) +
		"] | 下发客户端: " + strconv.Itoa(t.ClientOutTotal)
	sigMeta := map[string]any{
		"direction":       "inbound",
		"protocol":        t.Protocol,
		"status":          status,
		"attempt":         t.Attempt,
		"upstream_total":  t.UpstreamInTotal,
		"by_carrier":      byCarrier,
		"cached_warm":     t.CachedWarm,
		"cached_cold":     t.CachedCold,
		"cache_status":    t.CacheStatus,
		"cache_note":      t.CacheNote,
		"client_total":    t.ClientOutTotal,
		"client_carriers": append([]string(nil), t.ClientOutCarriers...),
		"drop_reasons":    append([]string(nil), t.ClientOutDropReasons...),
		"fingerprints":    append([]string(nil), t.UpstreamInFps...),
	}
	level := "INFO"
	if status == "dropped" || status == "partial" {
		level = "WARNING"
	}
	reqID, model, accountID := t.RequestID, t.Model, t.AccountID
	t.mu.Unlock()
	logging.WithMeta(level, "thought_signature", reqID, model, accountID, "inbound", sigMeta, "%s", message)
}

// partTextText returns the text of a wire part ("" when absent).
func partTextText(part *wire.Part) string {
	if part.Text != nil {
		return *part.Text
	}
	return ""
}

func strValue(v any) string {
	s, _ := v.(string)
	return s
}

func boolText(v bool) string {
	if v {
		return "是"
	}
	return "否"
}
