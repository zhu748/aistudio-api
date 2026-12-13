package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"aistudioapi/internal/logging"
	"aistudioapi/internal/memorybudget"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/wire"
)

// This file ports the Python infrastructure/gateway/model_turns.py: restore
// exact upstream model turns echoed by a compatible client. Entries are
// scoped to the client key, upstream account, model and instructions, and
// live in bounded process memory.

const (
	defaultMaxTurnBytes  = 4 * 1024 * 1024
	defaultMaxCacheBytes = 64 * 1024 * 1024
	defaultMaxEntries    = 1000
	maxTurnParts         = 16384
	mediaHashChunk       = 65536
)

var tokenRe = regexp.MustCompile(`^v1_[A-Za-z0-9+/=_-]{16,}$`)

type turnLimits struct {
	cacheBytes   int
	maxEntries   int
	maxTurnBytes int
}

var (
	turnLimitsOnce sync.Once
	cachedLimits   turnLimits
)

func turnLimitsFor() turnLimits {
	turnLimitsOnce.Do(func() {
		cachedLimits = turnLimits{defaultMaxCacheBytes, defaultMaxEntries, defaultMaxTurnBytes}
		if override := strings.TrimSpace(os.Getenv("AISTUDIO_MODEL_TURN_CACHE_MB")); override != "" {
			if mb, err := strconv.Atoi(override); err == nil && mb > 0 {
				cacheBytes := mb * 1024 * 1024
				scale := float64(cacheBytes) / float64(defaultMaxCacheBytes)
				cachedLimits = turnLimits{
					cacheBytes:   cacheBytes,
					maxEntries:   clampInt(int(float64(defaultMaxEntries)*scale), 64, defaultMaxEntries),
					maxTurnBytes: clampInt(int(float64(defaultMaxTurnBytes)*scale), 256*1024, defaultMaxTurnBytes),
				}
				return
			}
		}
		budget := memorybudget.DetectMB()
		if budget <= 0 || budget > 1024 {
			return
		}
		if budget <= 512 {
			cachedLimits = turnLimits{12 * 1024 * 1024, 300, 1024 * 1024}
		} else {
			cachedLimits = turnLimits{32 * 1024 * 1024, 500, 2 * 1024 * 1024}
		}
	})
	return cachedLimits
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// hashMediaB64 fingerprints a base64 media string in bounded chunks.
func hashMediaB64(data string) string {
	digest := sha256.New()
	for index := 0; index < len(data); index += mediaHashChunk {
		end := index + mediaHashChunk
		if end > len(data) {
			end = len(data)
		}
		digest.Write([]byte(data[index:end]))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// ownerRef is one uniquely-owned function call occurrence.
type ownerRef struct {
	index int
	name  string
}

type resultOwners struct {
	byID  map[string]ownerRef
	count int
}

func buildResultOwners(parts []*wire.Part) *resultOwners {
	owners := &resultOwners{byID: map[string]ownerRef{}}
	counts := map[string]int{}
	var calls [][]any
	for _, part := range parts {
		if part.FunctionCall != nil {
			calls = append(calls, part.FunctionCall)
			if len(part.FunctionCall) > 2 {
				if id, ok := part.FunctionCall[2].(string); ok && id != "" {
					counts[id]++
				}
			}
		}
	}
	for index, call := range calls {
		if len(call) > 2 {
			if id, ok := call[2].(string); ok && id != "" && counts[id] == 1 {
				owners.byID[id] = ownerRef{index: index, name: wire.WireFunctionName(str(call[0]))}
			}
		}
	}
	owners.count = len(calls)
	return owners
}

// digestValue renders byID for hashing (deterministic key order).
func (o *resultOwners) digestValue() any {
	if o == nil {
		return nil
	}
	out := map[string]any{}
	for id, ref := range o.byID {
		out[id] = []any{ref.index, ref.name}
	}
	return out
}

type digestInput struct {
	wire   []any
	parsed wire.ParsedPart
	fileID string
}

func newDigestInput(part *wire.Part) digestInput {
	w := part.RawWire
	if w == nil {
		w = part.ToWire()
	}
	fileID := ""
	if id := wire.WireFileID(w); id != nil {
		fileID = *id
	}
	return digestInput{wire: w, parsed: wire.ParseResponsePart(w), fileID: fileID}
}

func inlineIdentity(w []any, media *[2]string) []any {
	raw := wire.GetAt(w, wire.PartInlineData)
	inline, _ := raw.([]any)
	identity := []any{media[0], hashMediaB64(media[1])}
	if inline != nil {
		identity = append(identity, inline[2:]...)
	}
	for len(identity) > 0 && identity[len(identity)-1] == nil {
		identity = identity[:len(identity)-1]
	}
	return identity
}

func toolOwnerValue(payload map[string]any) any {
	if payload == nil {
		return nil
	}
	raw, _ := payload["raw"].([]any)
	var extra any
	if len(raw) > 3 {
		extra = raw[3:]
	}
	args := payload["args"]
	if args == nil {
		args = payload["arguments"]
	}
	if args == nil {
		args = map[string]any{}
	}
	return []any{payload["name"], args, extra}
}

func partArgsValue(payload map[string]any) any {
	if v, ok := payload["args"]; ok {
		return v
	}
	if v, ok := payload["arguments"]; ok {
		return v
	}
	return map[string]any{}
}

// digestVisible chains the visible content of one role run. Returns the new
// digest and the updated legacy chain digest (nil when the legacy chain is
// inactive).
func digestVisible(previous string, model bool, parts []digestInput, owners *resultOwners, legacyPrefix *string) (string, *string) {
	var items []any
	type explicitResult struct {
		index int
		item  []any
	}
	var explicitResults []explicitResult
	var legacyMedia []int
	var text []string

	flushText := func() {
		if len(text) == 0 {
			return
		}
		value := strings.Join(text, "")
		if model {
			value = strings.TrimSpace(value)
		}
		if value != "" {
			items = append(items, []any{"text", value})
		}
		text = text[:0]
	}

	for _, input := range parts {
		parsed := input.parsed
		if parsed.Text != "" && !parsed.Thought {
			text = append(text, parsed.Text)
		}
		if parsed.FunctionCall != nil {
			flushText()
			items = append(items, []any{"call", parsed.FunctionCall["name"], partArgsValue(parsed.FunctionCall)})
		}
		if parsed.FunctionResponse != nil {
			flushText()
			name := parsed.FunctionResponse["name"]
			item := []any{"result", name, partArgsValue(parsed.FunctionResponse)}
			callID := ""
			if v, ok := parsed.FunctionResponse["call_id"].(string); ok && v != "" {
				callID = v
			} else if v, ok := parsed.FunctionResponse["id"].(string); ok && v != "" {
				callID = v
			}
			if callID != "" {
				if owners != nil {
					if owner, ok := owners.byID[callID]; ok && owner.name == str(name) {
						item = append(item, []any{"call", owner.index})
						explicitResults = append(explicitResults, explicitResult{index: owner.index, item: item})
					} else {
						// Unknown or ambiguous IDs must not be dropped from
						// identity or mapped by their name alone.
						item = append(item, []any{"unbound", callID})
					}
				} else {
					item = append(item, []any{"unbound", callID})
				}
			}
			items = append(items, item)
		}
		if parsed.InlineData != nil {
			flushText()
			media := append([]any{"media"}, inlineIdentity(input.wire, parsed.InlineData)...)
			if legacyPrefix != nil && len(media) > 3 {
				legacyMedia = append(legacyMedia, len(items))
			}
			items = append(items, media)
		} else if input.fileID != "" || parsed.ExecutableCode != nil || parsed.CodeExecutionResult != nil {
			flushText()
			var code, result any
			if parsed.ExecutableCode != nil {
				code = parsed.ExecutableCode
			}
			if parsed.CodeExecutionResult != nil {
				result = parsed.CodeExecutionResult
			}
			items = append(items, []any{"other", input.fileID, code, result})
		} else if !parsed.Thought && parsed.Text == "" && parsed.FunctionCall == nil && parsed.FunctionResponse == nil {
			// Signature-only carriers are intentionally invisible to matching.
			visible := append([]any{}, input.wire...)
			if len(visible) > wire.PartThoughtSignature {
				visible[wire.PartThoughtSignature] = nil
			}
			for len(visible) > 0 && visible[len(visible)-1] == nil {
				visible = visible[:len(visible)-1]
			}
			if len(visible) > 0 && !(len(visible) == 2 && visible[0] == nil && str(visible[1]) == "") {
				flushText()
				items = append(items, []any{"opaque", visible})
			}
		}
	}
	flushText()

	if owners != nil && len(items) > 1 && len(items) == len(explicitResults) && len(explicitResults) == owners.count {
		indexes := map[int]bool{}
		for _, er := range explicitResults {
			indexes[er.index] = true
		}
		if len(indexes) == owners.count {
			// Completion order is immaterial only for a whole result-only
			// batch with a verified one-to-one ID mapping.
			sorted := make([]explicitResult, len(explicitResults))
			copy(sorted, explicitResults)
			for i := 1; i < len(sorted); i++ {
				for j := i; j > 0 && sorted[j].index < sorted[j-1].index; j-- {
					sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
				}
			}
			items = items[:0]
			for _, er := range sorted {
				items = append(items, er.item)
			}
		}
	}

	current := signatures.Hash([]any{previous, model, items})
	if legacyPrefix == nil {
		return current, nil
	}
	if *legacyPrefix == previous && len(legacyMedia) == 0 {
		return current, &current
	}
	// The legacy chain truncates media identities to their first three fields.
	legacyItems := make([]any, len(items))
	copy(legacyItems, items)
	for _, index := range legacyMedia {
		if row, ok := legacyItems[index].([]any); ok && len(row) > 3 {
			legacyItems[index] = append([]any{}, row[:3]...)
		}
	}
	legacy := signatures.Hash([]any{*legacyPrefix, model, legacyItems})
	return current, &legacy
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func partText(part *wire.Part) string {
	if part.Text != nil {
		return *part.Text
	}
	return ""
}

// Migration keys distinguish empty fragments and require a non-nil list.
// Warm replay only compares the concatenated text.
func thoughtTexts(parts []*wire.Part, keepEmpty bool) []string {
	texts := []string{}
	for _, part := range parts {
		if part.Thought {
			if text := partText(part); keepEmpty || text != "" {
				texts = append(texts, text)
			}
		}
	}
	return texts
}

// carrierPayload fingerprints everything besides the structured slots.
func carrierPayload(w []any, part wire.ParsedPart) []any {
	var textValue any
	if part.TextPresent {
		textValue = part.Text
	}
	var inline any
	if part.InlineData != nil {
		inline = inlineIdentity(w, part.InlineData)
	}
	structured := map[int]bool{
		wire.PartThoughtLead: true, wire.PartText: true, wire.PartInlineData: true,
		wire.PartFunctionCall: true, wire.PartFunctionResponse: true,
		wire.PartExecutableCode: true, wire.PartCodeResult: true,
		wire.PartThoughtFlag: true, wire.PartFunctionResponseAlt: true,
		wire.PartThoughtAltFlag: true, wire.PartThoughtSignature: true,
		wire.PartVideoMetadata: true,
	}
	var opaque []any
	for index, value := range w {
		if value != nil && !structured[index] {
			opaque = append(opaque, []any{index, value})
		}
	}
	return []any{
		part.Thought, textValue, toolOwnerValue(part.FunctionCall), toolOwnerValue(part.FunctionResponse),
		inline, part.ExecutableCode, part.CodeExecutionResult, opaque,
	}
}

// callCohort fingerprints every call's stable ID and carrier, in batch order.
func callCohort(wires [][]any, parsed []wire.ParsedPart) (string, []string) {
	var members []any
	var signatureList []string
	ids := map[string]bool{}
	for i, part := range parsed {
		if part.FunctionCall == nil {
			continue
		}
		callID, _ := part.FunctionCall["call_id"].(string)
		_, nameOK := part.FunctionCall["name"].(string)
		_, argsOK := part.FunctionCall["args"].(map[string]any)
		if callID == "" || ids[callID] || !nameOK || !argsOK {
			return "", nil
		}
		ids[callID] = true
		members = append(members, []any{callID, carrierPayload(wires[i], part)})
		sig := signatures.ValidThoughtSignatureOrNone(part.ThoughtSignature)
		if sig == signatures.SkipThoughtSignature {
			sig = ""
		}
		signatureList = append(signatureList, sig)
	}
	return signatures.Hash(members), signatureList
}

func thoughtDigest(parts []wire.ParsedPart) string {
	var sb strings.Builder
	for _, part := range parts {
		if part.Thought {
			sb.WriteString(part.Text)
		}
	}
	if sb.Len() == 0 {
		return ""
	}
	return signatures.Hash(sb.String())
}

// signedOwners yields digests of signed carriers with stable offsets.
func signedOwners(wires [][]any, parts []wire.ParsedPart) []string {
	var owners []string
	textOffset, thoughtOffset, callOrdinal := 0, 0, 0
	for i, part := range parts {
		if part.ThoughtSignature != "" {
			var offset any
			switch {
			case part.FunctionCall != nil:
				offset = nil
			case part.Thought:
				offset = thoughtOffset
			default:
				offset = textOffset
			}
			normalized := strings.TrimRight(strings.ReplaceAll(strings.ReplaceAll(part.ThoughtSignature, "-", "+"), "_", "/"), "=")
			payload := carrierPayload(wires[i], part)
			tuple := make([]any, 0, 3+len(payload))
			tuple = append(tuple, normalized, callOrdinal, offset)
			tuple = append(tuple, payload...)
			owners = append(owners, signatures.Hash(tuple))
		}
		if part.FunctionCall != nil {
			callOrdinal++
		}
		if part.Thought {
			thoughtOffset += utf8.RuneCountInString(part.Text)
		} else {
			textOffset += utf8.RuneCountInString(part.Text)
		}
	}
	return owners
}

// ownersMatch checks the echoed owners form a subsequence of the saved ones.
func ownersMatch(echoed, saved []string) bool {
	remaining := saved
	for _, owner := range echoed {
		found := false
		for i, candidate := range remaining {
			if candidate == owner {
				remaining = remaining[i+1:]
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func partsToWires(parts []*wire.Part) [][]any {
	wires := make([][]any, 0, len(parts))
	for _, part := range parts {
		wires = append(wires, part.ToWire())
	}
	return wires
}

func parseWires(wires [][]any) []wire.ParsedPart {
	parsed := make([]wire.ParsedPart, 0, len(wires))
	for _, w := range wires {
		parsed = append(parsed, wire.ParseResponsePart(w))
	}
	return parsed
}

func explicitOwnersMatch(parts []*wire.Part, saved [][]any) bool {
	anySigned := false
	for _, part := range parts {
		if part.ThoughtSignature != "" {
			anySigned = true
			break
		}
	}
	if !anySigned {
		return true
	}
	wires := partsToWires(parts)
	return ownersMatch(signedOwners(wires, parseWires(wires)), signedOwners(saved, parseWires(saved)))
}

func verifiedCohort(parts []*wire.Part, owners *resultOwners, proof *signatures.TurnSignatureProof) bool {
	if proof.Cohort == "" || len(proof.Signatures) != owners.count {
		return false
	}
	wires := partsToWires(parts)
	parsed := parseWires(wires)
	cohort, sigs := callCohort(wires, parsed)
	thought := thoughtDigest(parsed)
	return cohort == proof.Cohort &&
		len(sigs) == len(proof.Signatures) &&
		(thought == "" || thought == proof.Thought) &&
		ownersMatch(signedOwners(wires, parsed), proof.Owners)
}

func withObservedTurn(turn, state string, owners *resultOwners) string {
	return signatures.Hash([]any{turn, "observed", state, owners.digestValue()})
}

func echoedCallIDsMatch(parts []*wire.Part, saved [][]any, owners *resultOwners) bool {
	var echoed []string
	for _, part := range parts {
		if part.FunctionCall != nil && len(part.FunctionCall) > 2 {
			if id, ok := part.FunctionCall[2].(string); ok && id != "" {
				echoed = append(echoed, id)
			}
		}
	}
	if len(echoed) == 0 {
		return true
	}
	if len(echoed) != len(owners.byID) {
		return false
	}
	ordinal := 0
	for _, w := range saved {
		call := wire.ParseResponsePart(w).FunctionCall
		if call != nil {
			if callID, ok := call["call_id"].(string); ok && callID != "" {
				if owner, exists := owners.byID[callID]; exists && owner.index != ordinal {
					return false
				}
			}
			ordinal++
		}
	}
	return ordinal == owners.count
}

// fillMissingCalls backfills signatures in call order; returns fill count.
func fillMissingCalls(contents []*wire.Content, signatureSeq []string) ([]*wire.Content, int) {
	result := make([]*wire.Content, 0, len(contents))
	fills := 0
	pos := 0
	next := func() string {
		if pos < len(signatureSeq) {
			v := signatureSeq[pos]
			pos++
			return v
		}
		return ""
	}
	for _, content := range contents {
		var updated []*wire.Part
		for index, part := range content.Parts {
			if part.FunctionCall == nil {
				continue
			}
			signature := next()
			if signature != "" && part.ThoughtSignature == "" && part.RawWire == nil {
				if updated == nil {
					updated = append([]*wire.Part{}, content.Parts...)
				}
				clone := *part
				clone.ThoughtSignature = signature
				updated[index] = &clone
				fills++
			}
		}
		if updated != nil {
			result = append(result, &wire.Content{Role: content.Role, Parts: updated})
		} else {
			result = append(result, content)
		}
	}
	return result, fills
}

// migrateExternalSignatures keeps the imported payload and replaces its
// unusable thought state with SKIP sentinels on the lead calls.
func migrateExternalSignatures(contents []*wire.Content) ([]*wire.Content, int) {
	result := make([]*wire.Content, 0, len(contents))
	lead := true
	skipFills := 0
	for _, content := range contents {
		var parts []*wire.Part
		for _, part := range content.Parts {
			signature := part.ThoughtSignature
			if part.FunctionCall != nil {
				if lead {
					signature = signatures.SkipThoughtSignature
					skipFills++
				} else {
					signature = ""
				}
				lead = false
			} else if signature != "" {
				if partText(part) == "" && part.InlineData == nil && part.FileID == nil &&
					part.FunctionResponse == nil && part.ExecutableCode == nil && part.CodeExecutionResult == nil {
					continue // standalone signature carrier
				}
				signature = ""
			}
			if signature == part.ThoughtSignature {
				parts = append(parts, part)
			} else {
				clone := *part
				clone.ThoughtSignature = signature
				parts = append(parts, &clone)
			}
		}
		if len(parts) > 0 {
			result = append(result, &wire.Content{Role: content.Role, Parts: parts})
		}
	}
	return result, skipFills
}

// HistorySignatureMigration tracks eligible unobserved turns for a single
// native Gemini request.
type HistorySignatureMigration struct {
	Scope      string
	Candidates map[int]bool
	Retrying   bool
}

// NewHistorySignatureMigration creates a per-request migration tracker.
func NewHistorySignatureMigration() *HistorySignatureMigration {
	return &HistorySignatureMigration{Candidates: map[int]bool{}}
}

// ModelTurnContext identifies the tail of a prepared conversation.
type ModelTurnContext struct {
	history       *ModelTurnHistory
	Scope         string
	Prefix        string
	MigratedTurns []string
	trace         *signatures.Trace
}

// Capture creates a capture bound to this context.
func (m *ModelTurnContext) Capture() *ModelTurnCapture {
	return &ModelTurnCapture{context: m, maxTurnBytes: turnLimitsFor().maxTurnBytes, trace: m.trace}
}

type turnEntry struct {
	raw   []byte // nil marks a withheld conflict
	token string
	size  int
	state string
}

type entryKey struct {
	scope string
	turn  string
}

// ModelTurnHistory is a bounded LRU of complete signed turns keyed by
// cumulative visible history.
type ModelTurnHistory struct {
	mu                 sync.Mutex
	entries            map[entryKey]*turnEntry
	order              []entryKey
	acceptedMigrations map[entryKey]bool
	acceptedOrder      []entryKey
	bytes              int
	limits             turnLimits
}

// NewModelTurnHistory creates the process-level model turn cache.
func NewModelTurnHistory() *ModelTurnHistory {
	return &ModelTurnHistory{
		entries:            map[entryKey]*turnEntry{},
		acceptedMigrations: map[entryKey]bool{},
		limits:             turnLimitsFor(),
	}
}

func (h *ModelTurnHistory) touchLocked(key entryKey) {
	for i, k := range h.order {
		if k == key {
			h.order = append(h.order[:i], h.order[i+1:]...)
			break
		}
	}
	h.order = append(h.order, key)
}

func (h *ModelTurnHistory) touchAcceptedLocked(key entryKey) {
	for i, k := range h.acceptedOrder {
		if k == key {
			h.acceptedOrder = append(h.acceptedOrder[:i], h.acceptedOrder[i+1:]...)
			break
		}
	}
	h.acceptedOrder = append(h.acceptedOrder, key)
}

func (h *ModelTurnHistory) removeOrderLocked(key entryKey) {
	for i, k := range h.order {
		if k == key {
			h.order = append(h.order[:i], h.order[i+1:]...)
			return
		}
	}
}

// Prepare restores exact model turns and returns the rewritten contents plus
// the continuation token for wire slot 11.
func (h *ModelTurnHistory) Prepare(scope string, contents []*wire.Content, migration *HistorySignatureMigration, trace *signatures.Trace) ([]*wire.Content, string, *ModelTurnContext) {
	restored := make([]*wire.Content, 0, len(contents))
	previous := ""
	token := ""
	compatible := true
	var owners *resultOwners
	modelTurnIndex := 0
	var migratedTurns []string
	hasModelTurn := false
	for _, c := range contents {
		if c.Role == "model" {
			hasModelTurn = true
			break
		}
	}
	if migration != nil && !migration.Retrying {
		migration.Scope = scope
		migration.Candidates = map[int]bool{}
	}
	cache := signatures.Global
	var legacyPrevious *string
	if hasModelTurn && cache.HasOldObservations() {
		empty := ""
		legacyPrevious = &empty
	}

	for start := 0; start < len(contents); {
		if !compatible {
			if trace != nil {
				remStart := start
				for remStart < len(contents) {
					isModel := contents[remStart].Role == "model"
					remEnd := remStart + 1
					for remEnd < len(contents) && (contents[remEnd].Role == "model") == isModel {
						remEnd++
					}
					if isModel {
						modelTurnIndex++
						remCalls := 0
						for _, content := range contents[remStart:remEnd] {
							for _, part := range content.Parts {
								if part.FunctionCall != nil {
									remCalls++
								}
							}
						}
						trace.RecordReplayTurn(modelTurnIndex, "miss", "chain_broken", remCalls, 0, false)
					}
					remStart = remEnd
				}
			}
			restored = append(restored, contents[start:]...)
			break
		}
		model := contents[start].Role == "model"
		end := start + 1
		for end < len(contents) && (contents[end].Role == "model") == model {
			end++
		}
		var parts []*wire.Part
		for _, content := range contents[start:end] {
			parts = append(parts, content.Parts...)
		}
		inputs := make([]digestInput, 0, len(parts))
		for _, part := range parts {
			inputs = append(inputs, newDigestInput(part))
		}
		previous, legacyPrevious = digestVisible(previous, model, inputs, owners, legacyPrevious)
		if model {
			owners = buildResultOwners(parts)
		} else {
			owners = nil
		}
		var entry *turnEntry
		if model {
			modelTurnIndex++
			token = ""
			rewritten := false
			for _, p := range parts {
				if p.CompatArgsRewritten || p.CompatNameRewritten {
					rewritten = true
					break
				}
			}
			if rewritten {
				// Fallback names and arguments can equal genuine observed
				// values; neither a whole-turn capture nor a cold cohort
				// proves this occurrence or its descendants.
				if trace != nil {
					reason := "rewritten_call_name"
					for _, p := range parts {
						if p.CompatArgsRewritten {
							reason = "rewritten_call_arguments"
							break
						}
					}
					trace.RecordReplayTurn(modelTurnIndex, "conflict", reason, countCalls(parts), 0, false)
				}
				restored = append(restored, contents[start:end]...)
				compatible = false
				start = end
				continue
			}
			key := entryKey{scope, previous}
			h.mu.Lock()
			if e, ok := h.entries[key]; ok {
				h.touchLocked(key)
				entry = e
			}
			h.mu.Unlock()
		}
		if entry != nil {
			if migration != nil && !migration.Retrying {
				migration.Candidates = map[int]bool{}
			}
			if entry.raw == nil {
				// Conflicting captures for the same visible history.
				if trace != nil {
					trace.RecordReplayTurn(modelTurnIndex, "conflict", "warm_conflict_withheld", countCalls(parts), 0, false)
				}
				restored = append(restored, contents[start:end]...)
				compatible = false
				start = end
				continue
			}
			var saved [][]any
			if err := decodeWireArray(entry.raw, &saved); err != nil {
				restored = append(restored, contents[start:end]...)
				compatible = false
				start = end
				continue
			}
			echoedThought := strings.Join(thoughtTexts(parts, false), "")
			mismatch := ""
			if echoedThought != "" && signatures.Hash(echoedThought) != thoughtDigest(parseWires(saved)) {
				mismatch = "thought_digest_mismatch"
			} else if !explicitOwnersMatch(parts, saved) {
				mismatch = "explicit_owner_mismatch"
			} else if !echoedCallIDsMatch(parts, saved, owners) {
				mismatch = "call_id_mismatch"
			}
			if mismatch != "" {
				if trace != nil {
					trace.RecordReplayTurn(modelTurnIndex, "conflict", mismatch, countCalls(parts), 0, false)
				}
				restored = append(restored, contents[start:end]...)
				compatible = false
				start = end
				continue
			}
			// Rebuild with the client's echoed call ids in order.
			var ids []string
			for _, part := range parts {
				if part.FunctionCall != nil {
					id := ""
					if len(part.FunctionCall) > 2 {
						id = str(part.FunctionCall[2])
					}
					ids = append(ids, id)
				}
			}
			idPos := 0
			rebuilt := make([]*wire.Part, 0, len(saved))
			for _, w := range saved {
				part := wire.DecodePart(w)
				if part.FunctionCall != nil {
					callID := ""
					if idPos < len(ids) {
						callID = ids[idPos]
					}
					idPos++
					base := []any{part.FunctionCall[0]}
					if len(part.FunctionCall) > 1 {
						base = append(base, part.FunctionCall[1])
					}
					if callID != "" {
						base = append(base, callID)
					}
					part.FunctionCall = base
					index := wire.PartFunctionCall
					if len(w) <= index {
						index = wire.PartFunctionCallAlt
					} else if _, ok := w[index].([]any); !ok {
						index = wire.PartFunctionCallAlt
					}
					if payload, ok := w[index].([]any); ok {
						if callID != "" {
							if len(payload) < 3 {
								w[index] = append(payload, callID)
							} else {
								payload[2] = callID
							}
						} else if len(payload) >= 3 {
							payload[2] = nil
							if len(payload) == 3 {
								w[index] = payload[:2]
							}
						}
					}
				}
				part.RawWire = w
				rebuilt = append(rebuilt, part)
			}
			restored = append(restored, &wire.Content{Role: "model", Parts: rebuilt})
			token = entry.token
			previous = withObservedTurn(previous, entry.state, owners)
			if trace != nil {
				restoredSigs := 0
				for _, p := range rebuilt {
					if p.ThoughtSignature != "" && p.ThoughtSignature != signatures.SkipThoughtSignature {
						restoredSigs++
					}
				}
				trace.RecordReplayTurn(modelTurnIndex, "warm_hit", "", countCalls(parts), restoredSigs, entry.token != "")
			}
			start = end
			continue
		}
		if model {
			found, proof := cache.LookupTurn(scope, previous)
			if found {
				if migration != nil && !migration.Retrying {
					migration.Candidates = map[int]bool{}
				}
				if proof != nil && verifiedCohort(parts, owners, proof) {
					fillSeq := make([]string, len(proof.Signatures))
					copy(fillSeq, proof.Signatures)
					filled, restoredSigs := fillMissingCalls(contents[start:end], fillSeq)
					restored = append(restored, filled...)
					previous = withObservedTurn(previous, proof.State, owners)
					if trace != nil {
						trace.RecordReplayTurn(modelTurnIndex, "cold_hit", "", countCalls(parts), restoredSigs, false)
					}
				} else {
					// Unverified or conflicting history cannot unlock any
					// later turn, even though its visible digest matches.
					if trace != nil {
						reason := "cold_cohort_mismatch"
						if proof == nil {
							reason = "cold_conflict_withheld"
						}
						trace.RecordReplayTurn(modelTurnIndex, "conflict", reason, countCalls(parts), 0, false)
					}
					restored = append(restored, contents[start:end]...)
					compatible = false
				}
				start = end
				continue
			}
			var calls [][]any
			for _, part := range parts {
				if part.FunctionCall != nil {
					calls = append(calls, part.FunctionCall)
				}
			}
			seenOld := false
			if legacyPrevious != nil {
				for ordinal, call := range calls {
					if len(call) > 2 {
						if id, ok := call[2].(string); ok && id != "" {
							if _, owned := owners.byID[id]; owned {
								if cache.SawOldCall(scope, *legacyPrevious, ordinal, id, wire.WireFunctionName(str(call[0])), call[1]) {
									seenOld = true
									break
								}
							}
						}
					}
				}
			}
			hasExplicitRealSig := false
			for _, part := range parts {
				if part.ThoughtSignature != "" && part.ThoughtSignature != signatures.SkipThoughtSignature {
					hasExplicitRealSig = true
					break
				}
			}
			thoughtList := thoughtTexts(parts, true)
			joinedThoughts := strings.Join(thoughtList, "")
			if seenOld {
				// A legacy per-call record can neither authorize a replay
				// nor expand the SKIP fallback: forward untouched.
				if migration != nil && !migration.Retrying {
					migration.Candidates = map[int]bool{}
				}
				if trace != nil {
					trace.RecordReplayTurn(modelTurnIndex, "miss", "legacy_seen_old", len(calls), 0, false)
				}
				restored = append(restored, contents[start:end]...)
				compatible = false
			} else if hasExplicitRealSig {
				allPlain := true
				for _, part := range parts {
					if part.RawWire != nil {
						allPlain = false
						break
					}
				}
				accepted := false
				if migration != nil && allPlain {
					var signedWires []any
					for index, part := range parts {
						if part.ThoughtSignature != "" {
							signedWires = append(signedWires, []any{index, part.ToWire()})
						}
					}
					migrationKey := signatures.Hash([]any{previous, "signature_migration", wireCallsValue(calls), thoughtList, signedWires})
					key := entryKey{scope, migrationKey}
					h.mu.Lock()
					accepted = h.acceptedMigrations[key]
					if accepted {
						h.touchAcceptedLocked(key)
					}
					h.mu.Unlock()
					if accepted || (migration.Retrying && migration.Scope == scope && migration.Candidates[modelTurnIndex]) {
						if accepted && !migration.Retrying {
							migration.Candidates = map[int]bool{}
						}
						migrated, skipFills := migrateExternalSignatures(contents[start:end])
						restored = append(restored, migrated...)
						previous = migrationKey
						migratedTurns = append(migratedTurns, migrationKey)
						if trace != nil {
							action := "miss"
							if skipFills > 0 {
								action = "skip_fill"
							}
							trace.RecordReplayTurn(modelTurnIndex, action, "external_signature_migrated", len(calls), skipFills, false)
						}
						start = end
						continue
					}
					if !migration.Retrying {
						migration.Candidates[modelTurnIndex] = true
					}
				}
				// Forward untouched; only patch a lead functionCall with no
				// signature at all (the one shape the validator rejects).
				var fcParts []*wire.Part
				for _, part := range parts {
					if part.FunctionCall != nil {
						fcParts = append(fcParts, part)
					}
				}
				leadUnsigned := len(fcParts) > 0 && fcParts[0].ThoughtSignature == ""
				if leadUnsigned {
					seq := make([]string, len(fcParts))
					seq[0] = signatures.SkipThoughtSignature
					filled, _ := fillMissingCalls(contents[start:end], seq)
					restored = append(restored, filled...)
				} else {
					restored = append(restored, contents[start:end]...)
				}
				var sigValues []any
				for _, part := range parts {
					if part.ThoughtSignature != "" && part.ThoughtSignature != signatures.SkipThoughtSignature {
						sigValues = append(sigValues, part.ThoughtSignature)
					}
				}
				var thoughtValue any
				if joinedThoughts != "" {
					thoughtValue = signatures.Hash(joinedThoughts)
				}
				previous = signatures.Hash([]any{previous, "explicit_sig_unobserved_v2", wireCallsValue(calls), sigValues, thoughtValue})
				if trace != nil {
					action := "miss"
					restoredSigs := 0
					if leadUnsigned {
						action = "skip_fill"
						restoredSigs = 1
					}
					trace.RecordReplayTurn(modelTurnIndex, action, "explicit_sig_unobserved", len(calls), restoredSigs, false)
				}
			} else if joinedThoughts != "" {
				// Unobserved turn with unsigned echoed thoughts: backfill the
				// SKIP sentinel on unsigned calls, binding the exact thought
				// digest into the unobserved prefix.
				seq := make([]string, len(parts))
				for i := range seq {
					seq[i] = signatures.SkipThoughtSignature
				}
				filled, missingFC := fillMissingCalls(contents[start:end], seq)
				restored = append(restored, filled...)
				previous = signatures.Hash([]any{previous, "unobserved", wireCallsValue(calls), signatures.Hash(joinedThoughts)})
				if trace != nil {
					action := "miss"
					if missingFC > 0 {
						action = "skip_fill"
					}
					trace.RecordReplayTurn(modelTurnIndex, action, "unobserved_thought", len(calls), missingFC, false)
				}
			} else {
				seq := make([]string, len(parts))
				for i := range seq {
					seq[i] = signatures.SkipThoughtSignature
				}
				filled, missingFC := fillMissingCalls(contents[start:end], seq)
				restored = append(restored, filled...)
				if len(calls) > 0 {
					previous = signatures.Hash([]any{previous, "unobserved", wireCallsValue(calls)})
				}
				if trace != nil {
					action := "miss"
					if missingFC > 0 {
						action = "skip_fill"
					}
					trace.RecordReplayTurn(modelTurnIndex, action, "scope_miss", len(calls), missingFC, false)
				}
			}
		} else {
			restored = append(restored, contents[start:end]...)
		}
		start = end
	}
	var context *ModelTurnContext
	if compatible && len(contents) > 0 && contents[len(contents)-1].Role != "model" {
		context = &ModelTurnContext{history: h, Scope: scope, Prefix: previous, MigratedTurns: migratedTurns, trace: trace}
	}
	return restored, token, context
}

func countCalls(parts []*wire.Part) int {
	count := 0
	for _, part := range parts {
		if part.FunctionCall != nil {
			count++
		}
	}
	return count
}

func wireCallsValue(calls [][]any) any {
	out := make([]any, 0, len(calls))
	for _, call := range calls {
		out = append(out, call)
	}
	return out
}

func decodeWireArray(data []byte, out *[][]any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(out)
}

// Store records a complete signed turn observed upstream.
func (h *ModelTurnHistory) Store(context *ModelTurnContext, parts [][]any, token string) {
	if context == nil {
		return
	}
	limits := h.limits
	if len(context.MigratedTurns) > 0 {
		h.mu.Lock()
		for _, turn := range context.MigratedTurns {
			key := entryKey{context.Scope, turn}
			if !h.acceptedMigrations[key] {
				h.acceptedOrder = append(h.acceptedOrder, key)
			}
			h.acceptedMigrations[key] = true
			h.touchAcceptedLocked(key)
		}
		for len(h.acceptedMigrations) > limits.maxEntries {
			oldest := h.acceptedOrder[0]
			delete(h.acceptedMigrations, oldest)
			h.acceptedOrder = h.acceptedOrder[1:]
		}
		h.mu.Unlock()
	}
	parsed := parseWires(parts)
	signable := token != ""
	if !signable {
		for _, part := range parsed {
			if part.FunctionCall != nil || part.Thought || part.ThoughtSignature != "" {
				signable = true
				break
			}
		}
	}
	if !signable {
		if context.trace != nil {
			context.trace.RecordCacheStore(false, false, "skipped", "no_signable_content")
		}
		return
	}
	inputs := make([]digestInput, 0, len(parts))
	for _, w := range parts {
		fileID := ""
		if id := wire.WireFileID(w); id != nil {
			fileID = *id
		}
		inputs = append(inputs, digestInput{wire: w, parsed: wire.ParseResponsePart(w), fileID: fileID})
	}
	turn, _ := digestVisible(context.Prefix, true, inputs, nil, nil)
	text := signatures.CanonicalJSON(anySlice(parts))
	if len(text) > limits.maxTurnBytes {
		if context.trace != nil {
			context.trace.RecordCacheStore(false, false, "disabled", "too_large")
		}
		return
	}
	sum := sha256.Sum256([]byte(text))
	state := hex.EncodeToString(sum[:])
	cohort, sigs := callCohort(parts, parsed)
	proof := &signatures.TurnSignatureProof{
		State:      state,
		Cohort:     cohort,
		Thought:    thoughtDigest(parsed),
		Owners:     signedOwners(parts, parsed),
		Signatures: sigs,
	}
	coldStored := signatures.Global.RememberTurn(context.Scope, turn, proof)
	raw := []byte(text)
	size := len(raw)
	entryToken := token
	if !coldStored {
		raw = nil
		entryToken = ""
		size = 0
	}
	key := entryKey{context.Scope, turn}
	warmConflict := false
	h.mu.Lock()
	if old, ok := h.entries[key]; ok {
		delete(h.entries, key)
		h.removeOrderLocked(key)
		h.bytes -= old.size
		if !bytesEqual(old.raw, raw) {
			// No occurrence ID distinguishes these captures on replay:
			// withhold both, even if another identical reroll arrives.
			raw = nil
			entryToken = ""
			size = 0
			warmConflict = true
		} else if old.token != entryToken {
			// Identical Parts can be restored, but there is no evidence for
			// which continuation token to use.
			entryToken = ""
		}
	}
	h.entries[key] = &turnEntry{raw: raw, token: entryToken, size: size, state: state}
	h.touchLocked(key)
	h.bytes += size
	for (len(h.entries) > limits.maxEntries || h.bytes > limits.cacheBytes) && len(h.order) > 0 {
		oldest := h.order[0]
		removed := h.entries[oldest]
		h.bytes -= removed.size
		delete(h.entries, oldest)
		h.order = h.order[1:]
	}
	h.mu.Unlock()
	if warmConflict {
		signatures.Global.MarkTurnConflict(context.Scope, turn)
		coldStored = false
	}
	if context.trace != nil {
		warmStored := raw != nil
		if warmStored && coldStored {
			context.trace.RecordCacheStore(true, true, "stored", "")
		} else {
			context.trace.RecordCacheStore(warmStored, coldStored, "conflict", "conflict_withheld")
		}
	}
}

func bytesEqual(a, b []byte) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return string(a) == string(b)
}

func anySlice(parts [][]any) []any {
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		out = append(out, p)
	}
	return out
}

// Clear drops all cached turns (session teardown).
func (h *ModelTurnHistory) Clear() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = map[entryKey]*turnEntry{}
	h.order = nil
	h.acceptedMigrations = map[entryKey]bool{}
	h.acceptedOrder = nil
	h.bytes = 0
}

// ModelTurnCapture accumulates one attempt's upstream parts.
type ModelTurnCapture struct {
	context       *ModelTurnContext
	parts         [][]any
	token         string
	size          int
	disabled      bool
	disableReason string
	maxTurnBytes  int
	trace         *signatures.Trace
}

// Add feeds observed raw parts and the latest response id token.
func (c *ModelTurnCapture) Add(parts [][]any, token string) {
	if c == nil || c.disabled {
		return
	}
	if token != "" && len(token) >= 20 && len(token) <= 4096 && tokenRe.MatchString(token) {
		c.token = token
	}
	for _, w := range parts {
		parsed := wire.ParseResponsePart(w)
		// Media can be large, and server-executed tool results are not
		// client-replayable function results. Do not restore such turns.
		if parsed.InlineData != nil || parsed.FileData != nil || parsed.VideoMetadata != nil || parsed.FunctionResponse != nil {
			c.disabled = true
			c.disableReason = "media_or_server_tool"
			c.parts = nil
			return
		}
		if parsed.FunctionCall != nil {
			if _, ok := parsed.FunctionCall["args"].(map[string]any); !ok {
				c.disabled = true
				c.disableReason = "malformed_call"
				c.parts = nil
				return
			}
			if _, ok := parsed.FunctionCall["raw"].([]any); !ok {
				c.disabled = true
				c.disableReason = "malformed_call"
				c.parts = nil
				return
			}
		}
		c.size += wireSizeEstimate(w)
		if c.size > c.maxTurnBytes || len(c.parts) >= maxTurnParts {
			c.disabled = true
			c.disableReason = "too_large"
			c.parts = nil
			return
		}
		c.parts = append(c.parts, w)
	}
}

// Finish stores the capture when the turn completed cleanly (STOP).
func (c *ModelTurnCapture) Finish(reason int) {
	if c == nil {
		return
	}
	if c.disabled || reason != wire.FinishStop || len(c.parts) == 0 {
		if c.trace != nil {
			switch {
			case c.disabled:
				c.trace.RecordCacheStore(false, false, "disabled", c.disableReason)
			case reason != wire.FinishStop:
				c.trace.RecordCacheStore(false, false, "skipped", "finish_reason_"+strconv.Itoa(reason))
			default:
				c.trace.RecordCacheStore(false, false, "skipped", "empty_parts")
			}
		}
		if c.disabled {
			logging.Debug("model-turns", "capture skipped: %s", c.disableReason)
		}
		return
	}
	c.context.history.Store(c.context, c.parts, c.token)
}

// wireSizeEstimate approximates the serialized JSON length cheaply.
func wireSizeEstimate(value any) int {
	switch v := value.(type) {
	case nil, bool:
		return 4
	case string:
		return len(v) + 2
	case int:
		return 8
	case int64:
		return 8
	case float64:
		return 16
	case json.Number:
		return len(v.String()) + 2
	case []any:
		total := 2
		for _, item := range v {
			total += wireSizeEstimate(item) + 1
		}
		return total
	case map[string]any:
		total := 0
		for k, item := range v {
			total += len(k) + 4 + wireSizeEstimate(item)
		}
		return total
	default:
		return 32
	}
}
