// Package signatures ports the Python tool_signatures module: a bounded
// persistent cache of upstream thought signatures plus a compact per-request
// observability trace of the whole signature lifecycle.
package signatures

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/wire"
)

// SkipThoughtSignature is the protocol's explicit skip literal.
const SkipThoughtSignature = wire.SkipThoughtSignature

// ValidThoughtSignature accepts an encoded signature or the skip literal.
func ValidThoughtSignature(signature any) bool {
	s, ok := signature.(string)
	if !ok {
		return false
	}
	if s == SkipThoughtSignature {
		return true
	}
	if s == "" || strings.ContainsAny(s, "\r\n") {
		return false
	}
	if decoded, err := base64.StdEncoding.DecodeString(s); err == nil {
		return len(decoded) > 0
	}
	// URL-safe (-/_) or unpadded variants: normalize then re-check. len%4==1
	// can never be valid Base64.
	if len(s)%4 == 1 {
		return false
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(s, "-", "+"), "_", "/")
	if pad := (4 - len(normalized)%4) % 4; pad > 0 {
		normalized += strings.Repeat("=", pad)
	}
	decoded, err := base64.StdEncoding.DecodeString(normalized)
	return err == nil && len(decoded) > 0
}

// ValidThoughtSignatureOrNone returns the signature when valid, else "".
func ValidThoughtSignatureOrNone(signature any) string {
	if ValidThoughtSignature(signature) {
		s, _ := signature.(string)
		return s
	}
	return ""
}

// TurnSignatureProof is one observed complete turn: digests and per-call
// signatures only.
type TurnSignatureProof struct {
	State      string
	Cohort     string // empty when absent
	Thought    string // empty when absent
	Owners     []string
	Signatures []string // "" means absent; SkipThoughtSignature never stored
}

// Equal compares two proofs field by field.
func (p *TurnSignatureProof) Equal(other *TurnSignatureProof) bool {
	if p == nil || other == nil {
		return p == other
	}
	return p.State == other.State && p.Cohort == other.Cohort &&
		p.Thought == other.Thought && stringSliceEqual(p.Owners, other.Owners) &&
		stringSliceEqual(p.Signatures, other.Signatures)
}

// asRecord serializes into the persisted 5-tuple wire form.
func (p *TurnSignatureProof) asRecord() []any {
	out := []any{p.State, nil, nil, []any{}, []any{}}
	if p.Cohort != "" {
		out[1] = p.Cohort
	}
	if p.Thought != "" {
		out[2] = p.Thought
	}
	owners := make([]any, 0, len(p.Owners))
	for _, o := range p.Owners {
		owners = append(owners, o)
	}
	out[3] = owners
	sigs := make([]any, 0, len(p.Signatures))
	for _, s := range p.Signatures {
		if s == "" {
			sigs = append(sigs, nil)
		} else {
			sigs = append(sigs, s)
		}
	}
	out[4] = sigs
	return out
}

func isDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func readTurnProof(value any) *TurnSignatureProof {
	row, ok := value.([]any)
	if !ok || len(row) != 5 {
		return nil
	}
	state, _ := row[0].(string)
	if !isDigest(state) {
		return nil
	}
	proof := &TurnSignatureProof{State: state}
	if v, ok := row[1].(string); ok && v != "" {
		if !isDigest(v) {
			return nil
		}
		proof.Cohort = v
	} else if row[1] != nil {
		return nil
	}
	if v, ok := row[2].(string); ok && v != "" {
		if !isDigest(v) {
			return nil
		}
		proof.Thought = v
	} else if row[2] != nil {
		return nil
	}
	owners, ok := row[3].([]any)
	if !ok {
		return nil
	}
	for _, o := range owners {
		s, _ := o.(string)
		if !isDigest(s) {
			return nil
		}
		proof.Owners = append(proof.Owners, s)
	}
	sigs, ok := row[4].([]any)
	if !ok {
		return nil
	}
	for _, s := range sigs {
		if s == nil {
			proof.Signatures = append(proof.Signatures, "")
			continue
		}
		str, ok := s.(string)
		if !ok || str == SkipThoughtSignature || !ValidThoughtSignature(str) {
			return nil
		}
		proof.Signatures = append(proof.Signatures, str)
	}
	return proof
}

// Scan only short ASCII keys and values such as call IDs and hex digests.
// Bound the extra pass when an escape appears at the end of a long string.
func writeCanonicalString(dst *bytes.Buffer, value string) {
	if len(value) > 128 {
		writeJSONNoEscape(dst, value)
		return
	}
	for i := range len(value) {
		c := value[i]
		if c < ' ' || c >= 0x80 || c == '"' || c == '\\' {
			writeJSONNoEscape(dst, value)
			return
		}
	}
	dst.WriteByte('"')
	dst.WriteString(value)
	dst.WriteByte('"')
}

func writeJSONNoEscape(dst *bytes.Buffer, v any) {
	enc := json.NewEncoder(dst)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) == nil {
		dst.Truncate(dst.Len() - 1) // Remove the encoder's trailing newline.
	}
}

// CanonicalJSON serializes history with sorted map keys and no HTML escaping.
// Hash uses the same bytes for persisted cache keys as well as in-memory lookups.
func CanonicalJSON(value any) string {
	return string(canonicalBytes(value))
}

func canonicalBytes(value any) []byte {
	var dst bytes.Buffer
	encodeCanonical(&dst, value)
	return dst.Bytes()
}

func encodeCanonical(dst *bytes.Buffer, value any) {
	switch v := value.(type) {
	case nil:
		dst.WriteString("null")
	case bool:
		if v {
			dst.WriteString("true")
		} else {
			dst.WriteString("false")
		}
	case string:
		writeCanonicalString(dst, v)
	case json.Number:
		dst.WriteString(v.String())
	case int:
		dst.Write(strconv.AppendInt(dst.AvailableBuffer(), int64(v), 10))
	case int64:
		dst.Write(strconv.AppendInt(dst.AvailableBuffer(), v, 10))
	case float64:
		b, _ := json.Marshal(v)
		dst.Write(b)
	case []any:
		dst.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				dst.WriteByte(',')
			}
			encodeCanonical(dst, item)
		}
		dst.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		dst.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				dst.WriteByte(',')
			}
			writeCanonicalString(dst, k)
			dst.WriteByte(':')
			encodeCanonical(dst, v[k])
		}
		dst.WriteByte('}')
	default:
		// Fall back to the standard marshaller without HTML escaping.
		writeJSONNoEscape(dst, v)
	}
}

// Hash canonicalizes then digests a value.
func Hash(value any) string {
	sum := sha256.Sum256(canonicalBytes(value))
	return hex.EncodeToString(sum[:])
}

// ToolHistoryText retains an orphan tool result as text without dropping it.
func ToolHistoryText(kind, name, callID string, payload any) string {
	return CanonicalJSON(map[string]any{
		kind: map[string]any{"name": name, "id": callID, "payload": payload},
	})
}

const (
	maxEntries        = 2048
	maxReplayBytes    = 8 * 1024 * 1024
	saveDebounce      = 2 * time.Second
	replayNamespace   = "by_scoped_turn_v2"
	oldReplaySpace    = "by_scoped_call_v1"
	conflictProofSize = 72
)

type turnRecord struct {
	proof *TurnSignatureProof // nil marks a conflict
	size  int
}

// Cache is the bounded persistent signature cache with a separate
// replay-provenance namespace. Keys are hashed: prompts and tool arguments
// never reach disk.
type Cache struct {
	mu          sync.Mutex
	saveMu      sync.Mutex
	path        string
	loaded      bool
	dirty       bool
	flushTimer  *time.Timer
	lastSave    time.Time
	signatures  map[string]string
	sigOrder    []string
	turns       map[string]*turnRecord
	turnOrder   []string
	oldScoped   map[string]bool
	oldOrder    []string
	replayBytes int
}

// Global is the process-wide cache instance.
var Global = NewCache("")

// NewCache creates a cache rooted at path (resolved lazily when empty).
func NewCache(path string) *Cache {
	return &Cache{
		path:       path,
		signatures: map[string]string{},
		turns:      map[string]*turnRecord{},
		oldScoped:  map[string]bool{},
	}
}

// ResolvePath computes the on-disk location from a data directory (or accepts
// an explicit .json file path directly without doubling the filename).
func (c *Cache) ResolvePath(dataDir string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.path != "" {
		return c.path
	}
	trimmed := strings.TrimSpace(dataDir)
	if trimmed == "" {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(trimmed), ".json") {
		c.path = trimmed
	} else {
		c.path = filepath.Join(trimmed, "tool_signature_cache.json")
	}
	// Allow loading from disk even if a lookup ran before ResolvePath was called.
	c.loaded = false
	return c.path
}

func callKey(callID, name string, arguments any) string {
	if callID == "" || name == "" {
		return ""
	}
	if arguments == nil {
		arguments = map[string]any{}
	}
	return Hash([]any{callID, name, arguments})
}

func turnKey(scope, turn string) string {
	return Hash([]any{scope, turn})
}

// Remember records legacy response metadata without replay provenance.
func (c *Cache) Remember(callID, name string, arguments any, signature string) {
	key := callKey(callID, name, arguments)
	if key == "" || signature == SkipThoughtSignature || !ValidThoughtSignature(signature) {
		return
	}
	c.mu.Lock()
	c.ensureLoaded()
	c.storeSignatureLocked(key, signature)
	shouldSave := c.markDirtyLocked(false)
	c.mu.Unlock()
	if shouldSave {
		c.persistSnapshot()
	}
}

func (c *Cache) storeSignatureLocked(key, value string) {
	if _, exists := c.signatures[key]; !exists {
		c.sigOrder = append(c.sigOrder, key)
	} else {
		c.touchSignatureLocked(key)
	}
	c.signatures[key] = value
}

func (c *Cache) touchSignatureLocked(key string) {
	for i, k := range c.sigOrder {
		if k == key {
			c.sigOrder = append(c.sigOrder[:i], c.sigOrder[i+1:]...)
			break
		}
	}
	c.sigOrder = append(c.sigOrder, key)
}

func (c *Cache) touchTurnLocked(key string) {
	for i, k := range c.turnOrder {
		if k == key {
			c.turnOrder = append(c.turnOrder[:i], c.turnOrder[i+1:]...)
			break
		}
	}
	c.turnOrder = append(c.turnOrder, key)
}

func (c *Cache) touchOldLocked(key string) {
	for i, k := range c.oldOrder {
		if k == key {
			c.oldOrder = append(c.oldOrder[:i], c.oldOrder[i+1:]...)
			break
		}
	}
	c.oldOrder = append(c.oldOrder, key)
}

// proofSize estimates the persisted footprint without serializing twice.
func proofSize(proof *TurnSignatureProof) int {
	if proof == nil {
		return conflictProofSize
	}
	size := 290 + 67*len(proof.Owners)
	for _, sig := range proof.Signatures {
		if sig == "" {
			size += 5
		} else {
			size += len(sig) + 3
		}
	}
	return size
}

// MarkTurnConflict explicitly withholds a turn in the cold cache when the warm
// cache detects conflicting captures for the same visible digest.
func (c *Cache) MarkTurnConflict(scope, turn string) {
	key := turnKey(scope, turn)
	size := proofSize(nil)
	c.mu.Lock()
	c.ensureLoaded()
	if old, exists := c.turns[key]; exists {
		c.touchTurnLocked(key)
		if old.proof == nil {
			c.mu.Unlock()
			return
		}
		c.replayBytes -= old.size
		c.turns[key] = &turnRecord{proof: nil, size: size}
	} else {
		c.turns[key] = &turnRecord{proof: nil, size: size}
		c.turnOrder = append(c.turnOrder, key)
	}
	c.replayBytes += size
	shouldSave := c.markDirtyLocked(true)
	c.mu.Unlock()
	if shouldSave {
		c.persistSnapshot()
	}
}

// RememberTurn records a complete cohort; false means conflicting
// observations (the entry becomes a withheld marker).
func (c *Cache) RememberTurn(scope, turn string, proof *TurnSignatureProof) bool {
	key := turnKey(scope, turn)
	size := proofSize(proof)
	c.mu.Lock()
	c.ensureLoaded()
	old, exists := c.turns[key]
	if exists {
		c.touchTurnLocked(key)
		if old.proof == nil {
			c.mu.Unlock()
			// Already a conflict marker.
			return false
		}
		if old.proof.Equal(proof) {
			c.mu.Unlock()
			return true
		}
		// Conflicting capture: withhold both.
		c.replayBytes -= old.size
		size = proofSize(nil)
		c.turns[key] = &turnRecord{proof: nil, size: size}
	} else if size > maxReplayBytes {
		c.mu.Unlock()
		// Oversize records stay eligible only for the warm LRU.
		return true
	} else {
		c.turns[key] = &turnRecord{proof: proof, size: size}
		c.turnOrder = append(c.turnOrder, key)
	}
	c.replayBytes += size
	// A known conflict must not leave an older value usable on restart.
	shouldSave := c.markDirtyLocked(exists)
	c.mu.Unlock()
	if shouldSave {
		c.persistSnapshot()
	}
	return !exists
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (c *Cache) trimLocked() {
	for len(c.turns) > 0 && c.replayBytes > maxReplayBytes {
		key := c.turnOrder[0]
		rec := c.turns[key]
		c.replayBytes -= rec.size
		delete(c.turns, key)
		c.turnOrder[0] = ""
		c.turnOrder = c.turnOrder[1:]
	}
	for len(c.signatures)+len(c.oldScoped)+len(c.turns) > maxEntries {
		// Legacy metadata must not evict replay provenance.
		if len(c.signatures) > 0 {
			key := c.sigOrder[0]
			delete(c.signatures, key)
			c.sigOrder[0] = ""
			c.sigOrder = c.sigOrder[1:]
		} else if len(c.oldScoped) > 0 {
			key := c.oldOrder[0]
			delete(c.oldScoped, key)
			c.oldOrder[0] = ""
			c.oldOrder = c.oldOrder[1:]
		} else if len(c.turns) > 0 {
			key := c.turnOrder[0]
			rec := c.turns[key]
			c.replayBytes -= rec.size
			delete(c.turns, key)
			c.turnOrder[0] = ""
			c.turnOrder = c.turnOrder[1:]
		} else {
			break
		}
	}
}

func (c *Cache) markDirtyLocked(force bool) bool {
	c.trimLocked()
	c.dirty = true
	if c.path == "" {
		return false
	}
	now := time.Now()
	if force || now.Sub(c.lastSave) >= saveDebounce {
		if c.flushTimer != nil {
			c.flushTimer.Stop()
			c.flushTimer = nil
		}
		return true
	}
	if c.flushTimer == nil {
		delay := saveDebounce - now.Sub(c.lastSave)
		if delay < 50*time.Millisecond {
			delay = 50 * time.Millisecond
		}
		c.flushTimer = time.AfterFunc(delay, c.Flush)
	}
	return false
}

// Flush persists windowed dirty data (graceful shutdown hook and debounce timer).
func (c *Cache) Flush() {
	c.mu.Lock()
	if c.flushTimer != nil {
		c.flushTimer.Stop()
		c.flushTimer = nil
	}
	dirty := c.dirty && c.path != ""
	c.mu.Unlock()
	if dirty {
		c.persistSnapshot()
	}
}

// Lookup inspects legacy, unscoped metadata; not suitable for replay.
func (c *Cache) Lookup(callID, name string, arguments any) string {
	key := callKey(callID, name, arguments)
	if key == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLoaded()
	if value, ok := c.signatures[key]; ok {
		c.touchSignatureLocked(key)
		return value
	}
	return ""
}

// LookupTurn distinguishes a miss from withheld, conflicting evidence.
func (c *Cache) LookupTurn(scope, turn string) (bool, *TurnSignatureProof) {
	key := turnKey(scope, turn)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLoaded()
	rec, ok := c.turns[key]
	if !ok {
		return false, nil
	}
	c.touchTurnLocked(key)
	return true, rec.proof
}

// HasOldObservations reports whether v1 per-call rows exist.
func (c *Cache) HasOldObservations() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLoaded()
	return len(c.oldScoped) > 0
}

// SawOldCall reports whether a v1 row cannot be replayed or treated as a new
// fallback case.
func (c *Cache) SawOldCall(scope, turn string, ordinal int, callID, name string, arguments any) bool {
	if callID == "" || name == "" {
		return false
	}
	key := Hash([]any{callID, name, arguments, scope, turn, ordinal})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLoaded()
	if !c.oldScoped[key] {
		return false
	}
	c.touchOldLocked(key)
	return true
}

func (c *Cache) ensureLoaded() {
	if c.loaded {
		return
	}
	if c.path == "" {
		return
	}
	c.loaded = true
	data, err := os.ReadFile(c.path)
	if err != nil {
		return
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return
	}
	if byCall, ok := root["by_call"].(map[string]any); ok {
		for key, value := range byCall {
			str, ok := value.(string)
			if !ok || str == SkipThoughtSignature || !ValidThoughtSignature(str) {
				continue
			}
			c.storeSignatureLocked(key, str)
			if len(c.signatures) > maxEntries {
				oldest := c.sigOrder[0]
				delete(c.signatures, oldest)
				c.sigOrder = c.sigOrder[1:]
			}
		}
	}
	if old, ok := root[oldReplaySpace].(map[string]any); ok {
		for key := range old {
			if isDigest(key) {
				c.oldScoped[key] = true
				c.oldOrder = append(c.oldOrder, key)
				c.trimLocked()
			}
		}
	}
	if scoped, ok := root[replayNamespace].(map[string]any); ok {
		for key, value := range scoped {
			if !isDigest(key) {
				continue
			}
			proof := readTurnProof(value)
			size := proofSize(proof)
			if size > maxReplayBytes {
				continue
			}
			c.turns[key] = &turnRecord{proof: proof, size: size}
			c.turnOrder = append(c.turnOrder, key)
			c.replayBytes += size
			c.trimLocked()
		}
	}
}

// persistSnapshot copies state under c.mu, then performs JSON marshaling and
// atomic fsync+rename under c.saveMu without holding c.mu.
func (c *Cache) persistSnapshot() bool {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	path := c.path
	if path == "" || !c.dirty {
		c.mu.Unlock()
		return false
	}
	byCall := make(map[string]any, len(c.signatures))
	for key, value := range c.signatures {
		byCall[key] = value
	}
	old := make(map[string]any, len(c.oldScoped))
	for key := range c.oldScoped {
		old[key] = nil
	}
	scoped := make(map[string]any, len(c.turns))
	for key, rec := range c.turns {
		if rec.proof == nil {
			scoped[key] = nil
		} else {
			scoped[key] = rec.proof.asRecord()
		}
	}
	c.dirty = false
	c.lastSave = time.Now()
	c.mu.Unlock()

	payload := map[string]any{
		"by_call":       byCall,
		oldReplaySpace:  old,
		replayNamespace: scoped,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		c.requeueDirty()
		return false
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		c.requeueDirty()
		return false
	}
	tmpFile, err := os.CreateTemp(dir, ".tool_signature_cache-*.tmp")
	if err != nil {
		c.requeueDirty()
		return false
	}
	tmp := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmp)
		c.requeueDirty()
		return false
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmp)
		c.requeueDirty()
		return false
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmp)
		c.requeueDirty()
		return false
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		c.requeueDirty()
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		c.requeueDirty()
		return false
	}
	return true
}

func (c *Cache) requeueDirty() {
	c.mu.Lock()
	c.dirty = true
	c.mu.Unlock()
}

// RememberFunctionSignature caches a real signature delivered by the model.
func RememberFunctionSignature(callID, name string, arguments any, signature any) {
	if ValidThoughtSignature(signature) {
		s, _ := signature.(string)
		Global.Remember(callID, name, arguments, s)
	}
}
