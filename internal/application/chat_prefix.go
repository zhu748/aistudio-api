package application

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

const (
	prefixMaxDocumentBytes = 256 * 1024
	prefixMaxOwnerBytes    = 64 * 1024
	prefixMaxOwners        = 128
	prefixMaxDepth         = 64
)

// UnaryChatOwner records one signed thought text owner proven from raw wire output.
type UnaryChatOwner struct {
	Text      string
	Signature string
}

// UnaryChatPrefix verifies original thought-part boundaries for ordinary unary Chat.
// Route-local: never attached to Gemini JSON responses, traces, or caches.
type UnaryChatPrefix struct {
	Owners []UnaryChatOwner
}

type unaryChatPrefixContextKey struct{}

// WithUnaryChatPrefix attaches a route-local prefix proof carrier to ctx.
func WithUnaryChatPrefix(ctx context.Context, prefix *UnaryChatPrefix) context.Context {
	if prefix == nil {
		return ctx
	}
	return context.WithValue(ctx, unaryChatPrefixContextKey{}, prefix)
}

func unaryChatPrefixFromContext(ctx context.Context) *UnaryChatPrefix {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(unaryChatPrefixContextKey{}).(*UnaryChatPrefix)
	return p
}

// Inspect checks whether output carries unambiguous raw wire proof of signed leading thoughts.
func (p *UnaryChatPrefix) Inspect(output *domain.ModelOutput) {
	p.Owners = nil
	if output == nil || len(output.Candidates) != 1 {
		return
	}
	cand := output.Candidates[0]
	if cand.ToolInterrupted || !cand.FinishReasonSet || cand.FinishReason != wire.FinishStop || len(cand.OrderedParts) < 2 {
		return
	}
	for _, part := range cand.OrderedParts[:2] {
		if !part.Thought || !part.TextPresent || part.ThoughtSignature == "" {
			return
		}
	}
	p.Owners = readVerifiedPrefixOwners(output.RawResponse)
}

func readVerifiedPrefixOwners(raw string) []UnaryChatOwner {
	if raw == "" || len(raw) > prefixMaxDocumentBytes {
		return nil
	}
	if !isASCIIString(raw) && len(raw) > prefixMaxDocumentBytes/4 && len(raw) > prefixMaxDocumentBytes {
		return nil
	}
	if err := wire.ValidateJSONSurrogates(raw, false); err != nil {
		return nil
	}
	trimmed := trimJSONFrame(raw)
	if trimmed == "" {
		return nil
	}
	doc, err := parseStrictPrefixJSON(trimmed)
	if err != nil {
		return nil
	}
	root, ok := doc.([]any)
	if !ok || len(root) == 0 {
		return nil
	}
	var rows []any
	if _, _, ok := parsePrefixCandidate(root); ok {
		rows = []any{root}
	} else if len(root) == 1 {
		if inner, isList := root[0].([]any); isList {
			if _, _, candOK := parsePrefixCandidate(inner); !candOK {
				rows = inner
			} else {
				rows = root
			}
		} else {
			rows = root
		}
	} else {
		rows = root
	}

	var owners []UnaryChatOwner
	size := 0
	body := false
	stopped := false
	callIDs := make(map[string]bool)

	for _, item := range rows {
		if stopped {
			return nil
		}
		parts, isStop, ok := parsePrefixCandidate(item)
		if !ok {
			return nil
		}
		stopped = isStop
		for _, rawPart := range parts {
			part, ok := rawPart.([]any)
			if !ok || len(part) == 0 || len(part) > wire.PartThoughtSignature+1 {
				return nil
			}
			if text, marker, isSigned := prefixSignedText(part); isSigned {
				if body || len(owners) >= prefixMaxOwners || size+len(text)+len(marker) > prefixMaxOwnerBytes {
					return nil
				}
				size += len(text) + len(marker)
				if size > prefixMaxOwnerBytes || !isOpaquePrefixMarker(marker) {
					return nil
				}
				owners = append(owners, UnaryChatOwner{Text: text, Signature: marker})
				continue
			}
			body = true
			if isPrefixBodyText(part) && len(callIDs) == 0 {
				continue
			}
			callID, ok := prefixCompleteCallID(part)
			if !ok || callIDs[callID] {
				return nil
			}
			callIDs[callID] = true
		}
	}
	if !stopped || len(owners) < 2 {
		return nil
	}
	return owners
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 127 {
			return false
		}
	}
	return true
}

func trimJSONFrame(raw string) string {
	s := trimPrefixSpaces(raw)
	if strings.HasPrefix(s, ")]}'") {
		s = trimPrefixSpaces(s[4:])
	}
	return strings.TrimRight(s, " \t\r\n")
}

func trimPrefixSpaces(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return s[i:]
}

func parsePrefixCandidate(raw any) ([]any, bool, bool) {
	row, ok := raw.([]any)
	if !ok || len(row) == 0 || len(row) > wire.ChunkResponseID+1 {
		return nil, false, false
	}
	for slot, val := range row {
		if slot == 0 || val == nil {
			continue
		}
		switch slot {
		case wire.ChunkUsage:
			if !isOrdinaryPrefixUsage(val) {
				return nil, false, false
			}
		case wire.ChunkResponseID:
			if _, ok := val.(string); !ok {
				return nil, false, false
			}
		default:
			return nil, false, false
		}
	}
	container, ok := row[0].([]any)
	if !ok || len(container) != 1 {
		return nil, false, false
	}
	cand, ok := container[0].([]any)
	if !ok || len(cand) < 1 || len(cand) > 5 {
		return nil, false, false
	}
	var slots [5]any
	copy(slots[:], cand)
	content, reason, other, message, ratings := slots[0], slots[1], slots[2], slots[3], slots[4]
	stop := false
	if reason != nil {
		n, isInt := strictIntValue(reason)
		if !isInt || n != wire.FinishStop {
			return nil, false, false
		}
		stop = true
	}
	if other != nil {
		return nil, false, false
	}
	if message != nil && message != "" {
		if !(stop && message == "STOP") {
			return nil, false, false
		}
	}
	if ratings != nil {
		if rList, ok := ratings.([]any); !ok || len(rList) != 0 {
			return nil, false, false
		}
	}
	if content == nil && stop {
		return nil, true, true
	}
	cList, ok := content.([]any)
	if !ok || len(cList) != 2 || cList[1] != "model" {
		return nil, false, false
	}
	parts, ok := cList[0].([]any)
	if !ok {
		return nil, false, false
	}
	return parts, stop, true
}

func isOrdinaryPrefixUsage(val any) bool {
	list, ok := val.([]any)
	if !ok || len(list) > 10 {
		return false
	}
	for i, item := range list {
		if item == nil {
			continue
		}
		switch i {
		case 0, 1, 2, 3, 9:
			n, isInt := strictIntValue(item)
			if !isInt || n < 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func strictIntValue(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	s := num.String()
	if strings.ContainsAny(s, ".eE") {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

func partNonNilCount(part []any) int {
	count := 0
	for _, v := range part {
		if v != nil {
			count++
		}
	}
	return count
}

func prefixSignedText(part []any) (string, string, bool) {
	if partNonNilCount(part) != 3 || len(part) <= wire.PartThoughtSignature {
		return "", "", false
	}
	text, okText := part[wire.PartText].(string)
	marker, okMarker := part[wire.PartThoughtSignature].(string)
	if !okText || !okMarker {
		return "", "", false
	}
	for _, flag := range []int{wire.PartThoughtLead, wire.PartThoughtFlag, wire.PartThoughtAltFlag} {
		if flag >= len(part) || part[flag] == nil {
			continue
		}
		val := part[flag]
		if flag == wire.PartThoughtAltFlag {
			if n, isInt := strictIntValue(val); isInt && n == 1 {
				return text, marker, true
			}
		} else if b, isBool := val.(bool); isBool && b {
			return text, marker, true
		}
	}
	return "", "", false
}

func isPrefixBodyText(part []any) bool {
	if partNonNilCount(part) != 1 || len(part) <= wire.PartText {
		return false
	}
	s, ok := part[wire.PartText].(string)
	return ok && s != ""
}

func prefixCompleteCallID(part []any) (string, bool) {
	count := partNonNilCount(part)
	hasSig := len(part) > wire.PartThoughtSignature && part[wire.PartThoughtSignature] != nil
	expectedPayload := count
	if hasSig {
		expectedPayload--
	}
	if expectedPayload != 1 {
		return "", false
	}
	var callRaw any
	for _, slot := range []int{wire.PartFunctionCall, wire.PartFunctionCallAlt} {
		if slot < len(part) && part[slot] != nil {
			callRaw = part[slot]
			break
		}
	}
	call, ok := callRaw.([]any)
	if !ok || len(call) != 3 {
		return "", false
	}
	name, ok1 := call[0].(string)
	callID, ok2 := call[2].(string)
	if !ok1 || !ok2 || strings.TrimSpace(name) == "" || strings.TrimSpace(callID) == "" {
		return "", false
	}
	args := call[1]
	switch v := args.(type) {
	case map[string]any:
		// Canonical JSON object args allowed directly.
	case []any:
		if !isCanonicalPrefixWireArgs(v, 0) {
			return "", false
		}
	default:
		return "", false
	}
	if hasSig {
		marker, ok := part[wire.PartThoughtSignature].(string)
		if !ok || !isOpaquePrefixMarker(marker) {
			return "", false
		}
	}
	return callID, true
}

func isCanonicalPrefixWireArgs(args []any, depth int) bool {
	if depth > prefixMaxDepth || len(args) != 1 {
		return false
	}
	return isCanonicalPrefixStructFields(args[0], depth+1)
}

func isCanonicalPrefixStructFields(raw any, depth int) bool {
	if depth > prefixMaxDepth {
		return false
	}
	fields, ok := raw.([]any)
	if !ok {
		return false
	}
	seen := make(map[string]bool, len(fields))
	for _, entry := range fields {
		pair, ok := entry.([]any)
		if !ok || len(pair) != 2 {
			return false
		}
		k, ok := pair[0].(string)
		if !ok || seen[k] {
			return false
		}
		seen[k] = true
		if !isCanonicalPrefixWireValue(pair[1], depth+1) {
			return false
		}
	}
	return true
}

func isCanonicalPrefixWireValue(raw any, depth int) bool {
	if depth > prefixMaxDepth {
		return false
	}
	list, ok := raw.([]any)
	if !ok || len(list) == 0 || len(list) > 6 {
		return false
	}
	switch len(list) {
	case 1:
		n, isInt := strictIntValue(list[0])
		return isInt && n == 0
	case 2:
		if list[0] != nil {
			return false
		}
		_, isNum := list[1].(json.Number)
		return isNum
	case 3:
		if list[0] != nil || list[1] != nil {
			return false
		}
		_, isStr := list[2].(string)
		return isStr
	case 4:
		if list[0] != nil || list[1] != nil || list[2] != nil {
			return false
		}
		_, isBool := list[3].(bool)
		return isBool
	case 5:
		for i := 0; i < 4; i++ {
			if list[i] != nil {
				return false
			}
		}
		inner, ok := list[4].([]any)
		return ok && len(inner) == 1 && isCanonicalPrefixStructFields(inner[0], depth+1)
	case 6:
		for i := 0; i < 5; i++ {
			if list[i] != nil {
				return false
			}
		}
		outer, ok := list[5].([]any)
		if !ok || len(outer) != 1 {
			return false
		}
		items, ok := outer[0].([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			if !isCanonicalPrefixWireValue(item, depth+1) {
				return false
			}
		}
		return true
	}
	return false
}

func isOpaquePrefixMarker(marker string) bool {
	if marker == "" || len(marker) > prefixMaxOwnerBytes || marker == wire.SkipThoughtSignature {
		return false
	}
	data, err := base64.StdEncoding.DecodeString(marker)
	if err != nil || len(data) == 0 || base64.StdEncoding.EncodeToString(data) != marker {
		return false
	}
	// If the bytes unwrap as our self-identifying signature envelope (even in
	// UTF-16/UTF-32 JSON), do not expose it as a raw Google marker.
	return !hasEnvelopeKey(data)
}

func hasEnvelopeKey(data []byte) bool {
	decoded := decodeJSONTextBytes(data)
	if len(decoded) == 0 {
		return false
	}
	var m map[string]any
	if json.Unmarshal(decoded, &m) != nil || m == nil {
		return false
	}
	_, exists := m["aistudio_thought_signature"]
	return exists
}

func decodeJSONTextBytes(data []byte) []byte {
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		return data[3:]
	}
	if len(data) >= 2 && ((data[0] == 0xFE && data[1] == 0xFF) || (data[0] == 0xFF && data[1] == 0xFE)) {
		bigEndian := data[0] == 0xFE
		if len(data)%2 != 0 {
			return nil
		}
		u16 := make([]uint16, 0, (len(data)-2)/2)
		for i := 2; i < len(data); i += 2 {
			if bigEndian {
				u16 = append(u16, uint16(data[i])<<8|uint16(data[i+1]))
			} else {
				u16 = append(u16, uint16(data[i+1])<<8|uint16(data[i]))
			}
		}
		var b strings.Builder
		for _, r := range utf16.Decode(u16) {
			b.WriteRune(r)
		}
		return []byte(b.String())
	}
	if utf8.Valid(data) {
		return data
	}
	return nil
}

var errInvalidStrictJSON = errors.New("invalid strict json")

func parseStrictPrefixJSON(raw string) (any, error) {
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.UseNumber()
	val, err := readStrictJSONValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errInvalidStrictJSON
	}
	return val, nil
}

func readStrictJSONValue(dec *json.Decoder, depth int) (any, error) {
	if depth > prefixMaxDepth {
		return nil, errInvalidStrictJSON
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	return parseStrictJSONToken(dec, tok, depth)
}

func parseStrictJSONToken(dec *json.Decoder, tok json.Token, depth int) (any, error) {
	if depth > prefixMaxDepth {
		return nil, errInvalidStrictJSON
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '[':
			var arr []any
			for dec.More() {
				v, err := readStrictJSONValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			end, err := dec.Token()
			if err != nil || end != json.Delim(']') {
				return nil, errInvalidStrictJSON
			}
			if arr == nil {
				arr = []any{}
			}
			return arr, nil
		case '{':
			obj := make(map[string]any)
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, errInvalidStrictJSON
				}
				if _, dup := obj[key]; dup {
					return nil, errInvalidStrictJSON
				}
				val, err := readStrictJSONValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				obj[key] = val
			}
			end, err := dec.Token()
			if err != nil || end != json.Delim('}') {
				return nil, errInvalidStrictJSON
			}
			return obj, nil
		default:
			return nil, errInvalidStrictJSON
		}
	default:
		return tok, nil
	}
}
