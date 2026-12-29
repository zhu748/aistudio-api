// Package modeldefs implements model profile defaults and thinking-level coercion.
package modeldefs

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"aistudioapi/internal/config"
)

//go:embed models_static.json
var staticModelsJSON []byte

// ModelInfo is a cached model catalog entry.
type ModelInfo = map[string]any

// InfoProvider supplies cached model metadata.
type InfoProvider interface {
	GetCachedModelInfo(model string) ModelInfo
}

var (
	infoMu       sync.RWMutex
	infoProvider InfoProvider
	staticModels []ModelInfo
	staticByName map[string]ModelInfo
	staticOnce   sync.Once
)

// SetInfoProvider installs the live model discovery provider.
func SetInfoProvider(p InfoProvider) {
	infoMu.Lock()
	infoProvider = p
	infoMu.Unlock()
}

// StaticModels returns the read-only embedded fallback catalog.
func StaticModels() []ModelInfo {
	staticOnce.Do(func() {
		var raw []ModelInfo
		if err := json.Unmarshal(staticModelsJSON, &raw); err != nil {
			return
		}
		staticModels = raw
		staticByName = make(map[string]ModelInfo, len(raw))
		// Catalog IDs can repeat. Retain the original ordered lookup's
		// first match, including when an alias precedes another row's ID.
		for _, m := range raw {
			id, _ := m["id"].(string)
			for _, name := range append(stringSlice(m["aliases"]), id) {
				key := NormalizeModelName(name)
				if key != "" && staticByName[key] == nil {
					staticByName[key] = m
				}
			}
		}
	})
	return staticModels
}

func liveInfo(model string) ModelInfo {
	infoMu.RLock()
	p := infoProvider
	infoMu.RUnlock()
	if p == nil {
		return nil
	}
	return p.GetCachedModelInfo(model)
}

// CachedInfo returns cached model metadata from live discovery or embedded static catalog.
func CachedInfo(model string) ModelInfo {
	if info := liveInfo(model); info != nil {
		return info
	}
	StaticModels()
	return staticByName[NormalizeModelName(model)]
}

// NormalizeModelName strips and lowercases a model id.
func NormalizeModelName(model string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(model), "models/"))
}

// CanonicalizeModelAlias resolves known aliases using live discovery info first, then static catalog.
func CanonicalizeModelAlias(model string) string {
	name := NormalizeModelName(model)
	if name == "" {
		return name
	}
	if id, _ := liveInfo(model)["id"].(string); strings.TrimSpace(id) != "" {
		return NormalizeModelName(id)
	}
	StaticModels()
	if id, _ := staticByName[name]["id"].(string); id != "" {
		return NormalizeModelName(id)
	}
	return name
}

// Defaults is the resolved per-model default set.
type Defaults struct {
	IsImageModel                 bool
	DefaultTools                 []string
	GenerationConfigDefaults     map[string]any
	ClearGenerationConfigIndexes []int
	LockGenerationConfigIndexes  []int
	SafetySettings               [][]any
	DisableSafetySettings        bool
	DropUnsupportedParams        bool
}

// Only cached inputs need presence bits: an explicit zero, null or empty
// list can override an inherited value. Generation settings merge by key.
type defaultsPatch struct {
	Defaults
	hasImage, hasTools, hasClear, hasLocks bool
	hasSafety, hasDisableSafety, hasDrop   bool
}

// Apply profiles in order into one request-owned result. Profile lists are
// additive, while an explicit model entry may replace them with an empty list.
func (d *Defaults) apply(other defaultsPatch, override bool) {
	if d.GenerationConfigDefaults == nil {
		d.GenerationConfigDefaults = make(map[string]any, len(other.GenerationConfigDefaults))
	}
	maps.Copy(d.GenerationConfigDefaults, other.GenerationConfigDefaults)
	if other.hasDrop {
		d.DropUnsupportedParams = other.DropUnsupportedParams
	}
	if !override {
		d.IsImageModel = d.IsImageModel || other.IsImageModel
		d.DisableSafetySettings = d.DisableSafetySettings || other.DisableSafetySettings
		if other.SafetySettings != nil {
			d.SafetySettings = other.SafetySettings
		}
		d.DefaultTools = appendUnique(d.DefaultTools, other.DefaultTools)
		d.ClearGenerationConfigIndexes = appendUnique(d.ClearGenerationConfigIndexes, other.ClearGenerationConfigIndexes)
		d.LockGenerationConfigIndexes = appendUnique(d.LockGenerationConfigIndexes, other.LockGenerationConfigIndexes)
		return
	}
	if other.hasImage {
		d.IsImageModel = other.IsImageModel
	}
	if other.hasTools {
		d.DefaultTools = slices.Clone(other.DefaultTools)
	}
	if other.hasClear {
		d.ClearGenerationConfigIndexes = slices.Clone(other.ClearGenerationConfigIndexes)
	}
	if other.hasLocks {
		d.LockGenerationConfigIndexes = slices.Clone(other.LockGenerationConfigIndexes)
	}
	if other.hasSafety {
		d.SafetySettings = other.SafetySettings
	}
	if other.hasDisableSafety {
		d.DisableSafetySettings = other.DisableSafetySettings
	}
}

func appendUnique[T comparable](dst, src []T) []T {
	if dst == nil {
		dst = make([]T, 0, len(src))
	}
	for _, v := range src {
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

type profile struct {
	exact    []string
	prefixes []string
	contains []string
	defaults defaultsPatch
}

func (p profile) matches(model string) bool {
	if slices.Contains(p.exact, model) {
		return true
	}
	for _, x := range p.prefixes {
		if strings.HasPrefix(model, x) {
			return true
		}
	}
	for _, x := range p.contains {
		if strings.Contains(model, x) {
			return true
		}
	}
	return false
}

var (
	cacheMu       sync.Mutex
	cachedRev     string
	cachedProf    []profile
	cachedOver    map[string]defaultsPatch
	cachedTopDrop bool
)

func lowerStringSlice(v any) []string {
	list := stringSlice(v)
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		norm := NormalizeModelName(s)
		if norm != "" {
			out = append(out, norm)
		}
	}
	return out
}

func parseProfiles(snapshot config.Snapshot) ([]profile, map[string]defaultsPatch, bool) {
	rev := snapshot.Revision
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if rev != "" && cachedRev == rev {
		return cachedProf, cachedOver, cachedTopDrop
	}
	md, _ := snapshot.Document["model_defaults"].(map[string]any)
	topDrop := boolField(md["drop_unsupported_params"])
	profiles := []profile{}
	if rawList, ok := md["profiles"].([]any); ok {
		for _, item := range rawList {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			var p profile
			if match, ok := m["match"].(map[string]any); ok {
				p.exact = lowerStringSlice(match["exact"])
				p.prefixes = lowerStringSlice(match["prefixes"])
				p.contains = lowerStringSlice(match["contains"])
			}
			p.defaults = defaultsFromMapping(m)
			profiles = append(profiles, p)
		}
	}
	overrides := map[string]defaultsPatch{}
	if models, ok := md["models"].(map[string]any); ok {
		for key, spelling := range ConfiguredModelKeys(models) {
			if mm, ok := models[spelling].(map[string]any); ok {
				overrides[key] = defaultsFromMapping(mm)
			}
		}
	}
	if rev != "" {
		cachedProf, cachedOver, cachedRev = profiles, overrides, rev
		cachedTopDrop = topDrop
	}
	return profiles, overrides, topDrop
}

// ConfiguredModelKeys gives the panel and the runtime the same config entry.
// Among valid mappings prefer an exact normalized key, then the first legacy
// spelling in lexical order. A malformed entry must not hide a valid one.
func ConfiguredModelKeys(models map[string]any) map[string]string {
	out := make(map[string]string, len(models))
	for key := range models {
		norm := NormalizeModelName(key)
		previous, found := out[norm]
		if found {
			_, valid := models[key].(map[string]any)
			_, oldValid := models[previous].(map[string]any)
			if valid != oldValid {
				if valid {
					out[norm] = key
				}
				continue
			}
		}
		if !found || key == norm || (previous != norm && key < previous) {
			out[norm] = key
		}
	}
	return out
}

func stringSlice(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func intSlice(v any) []int {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]int, 0, len(list))
	for _, x := range list {
		if n, ok := asInt(x); ok {
			out = append(out, n)
		}
	}
	return out
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

func boolField(v any) bool {
	b, _ := v.(bool)
	return b
}

func defaultsFromMapping(m map[string]any) defaultsPatch {
	var d defaultsPatch
	field := func(key string, present *bool) any {
		v, ok := m[key]
		*present = ok
		return v
	}
	d.IsImageModel = boolField(field("is_image_model", &d.hasImage))
	d.DefaultTools = stringSlice(field("default_tools", &d.hasTools))
	d.ClearGenerationConfigIndexes = intSlice(field("clear_generation_config_indexes", &d.hasClear))
	d.LockGenerationConfigIndexes = intSlice(field("lock_generation_config_indexes", &d.hasLocks))
	d.SafetySettings = coerceSafetySettings(field("safety_settings", &d.hasSafety))
	d.DisableSafetySettings = boolField(field("disable_safety_settings", &d.hasDisableSafety))
	d.DropUnsupportedParams = boolField(field("drop_unsupported_params", &d.hasDrop))
	if mm, ok := m["generation_config_defaults"].(map[string]any); ok {
		d.GenerationConfigDefaults = coerceGenerationDefaults(mm)
	}
	return d
}

var safetyCategories = map[string]int{
	"harassment": 7, "hate": 8, "hate_speech": 8, "sexually explicit": 9,
	"sexually_explicit": 9, "dangerous content": 10, "dangerous_content": 10,
	"civic_integrity": 11, "civic integrity": 11,
}

var safetyThresholds = map[string]int{
	"block_low_and_above": 1, "block_medium_and_above": 2, "block_only_high": 3,
	"block_none": 4, "off": 5,
}

func coerceSafetySettings(v any) [][]any {
	mm, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	var out [][]any
	for name, val := range mm {
		cat := 0
		if n, ok := asInt(val); ok {
			cat = n
		} else if s, ok := val.(string); ok {
			cat = safetyThresholds[strings.ToLower(s)]
		}
		if cat == 0 {
			continue
		}
		category := safetyCategories[strings.ToLower(name)]
		if category == 0 {
			if n, err := fmt.Sscanf(name, "%d", &category); err != nil || n == 0 {
				continue
			}
		}
		out = append(out, []any{nil, nil, category, cat})
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := out[i][2].(int)
		b, _ := out[j][2].(int)
		return a < b
	})
	return out
}

func coerceGenerationDefaults(raw map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range raw {
		switch k {
		case "thinking_config":
			if mm, ok := v.(map[string]any); ok {
				out["thinking_config"] = coerceThinkingConfig(mm)
			} else if list, ok := v.([]any); ok {
				out["thinking_config"] = list
			}
		case "media_resolution":
			out["media_resolution"] = coerceMediaResolution(v)
		case "image_output_mode", "response_modalities":
			out[k] = coerceImageOutputMode(v)
		case "safety_settings":
			out[k] = coerceSafetySettings(v)
		default:
			switch v.(type) {
			case int, int64, float64, json.Number, string, bool, []any:
				out[k] = v
			}
		}
	}
	return out
}

var thinkingLevelNames = map[string]int{
	"low": 1, "medium": 2, "high": 3, "minimal": 4, "min": 4, "minimum": 4,
	"very_high": 5, "veryhigh": 5, "extra_high": 6, "extrahigh": 6,
	"max": 6, "maximum": 6, "xhigh": 6,
}

func thinkingLevelFromValue(v any) (int, bool) {
	if n, ok := asInt(v); ok && n >= 1 && n <= 6 {
		return n, true
	}
	if s, ok := v.(string); ok {
		key := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "-", "_"))
		if n, ok := thinkingLevelNames[key]; ok {
			return n, true
		}
		if key == "none" || key == "off" || key == "disabled" {
			return 0, true
		}
	}
	return 0, false
}

func coerceThinkingConfig(mm map[string]any) []any {
	level, hasLevel := thinkingLevelFromValue(mm["level"])
	budget := -1
	mode := 1
	if b, ok := asInt(mm["budget"]); ok {
		budget = b
	} else if b, ok := asInt(mm["thinking_budget"]); ok {
		budget = b
	}
	if m, ok := asInt(mm["mode"]); ok {
		mode = m
	} else if hasLevel && level == 0 {
		mode = 0
	}
	wire := []any{mode}
	if budget >= 0 {
		wire = append(wire, budget)
	}
	if level > 0 {
		for len(wire) < 4 {
			wire = append(wire, nil)
		}
		wire[3] = level
	}
	return wire
}

func coerceMediaResolution(v any) int {
	switch x := v.(type) {
	case string:
		upper := strings.ToUpper(strings.ReplaceAll(x, "_", ""))
		upper = strings.ReplaceAll(upper, "MEDIARESOLUTION", "")
		switch upper {
		case "LOW":
			return 1
		case "MEDIUM":
			return 2
		case "HIGH":
			return 3
		}
		var parsed int
		if _, err := fmt.Sscanf(upper, "%d", &parsed); err == nil {
			return parsed
		}
	default:
		if n, ok := asInt(v); ok {
			return n
		}
	}
	return 2
}

func coerceImageOutputMode(v any) []any {
	switch x := v.(type) {
	case string:
		switch strings.ToLower(x) {
		case "text_and_image":
			return []any{2, 1}
		case "image_only", "image":
			return []any{2}
		}
	case []any:
		return x
	default:
		if n, ok := asInt(v); ok {
			return []any{n}
		}
	}
	return []any{2}
}

// The cached profile values are read-only. A resolved request owns its
// mutable configuration arrays, including nested schema and speech config.
func cloneDefaultValue(v any) any {
	switch value := v.(type) {
	case []any:
		out := slices.Clone(value)
		for i, item := range value {
			out[i] = cloneDefaultValue(item)
		}
		return out
	case map[string]any:
		out := maps.Clone(value)
		for k, item := range value {
			out[k] = cloneDefaultValue(item)
		}
		return out
	case [][]any:
		return cloneRows(value)
	default:
		return v
	}
}

func cloneRows(rows [][]any) [][]any {
	out := slices.Clone(rows)
	for i, row := range rows {
		out[i] = slices.Clone(row)
	}
	return out
}

// ResolveDefaults resolves defaults for a model.
func ResolveDefaults(model string) Defaults {
	return ResolveDefaultsFrom(config.Read(), model)
}

// ResolveDefaultsFrom resolves a model against the given config revision.
func ResolveDefaultsFrom(snapshot config.Snapshot, model string) Defaults {
	profiles, overrides, topDrop := parseProfiles(snapshot)
	plain := NormalizeModelName(model)
	canonical := CanonicalizeModelAlias(model)
	result := Defaults{DropUnsupportedParams: topDrop}
	for _, p := range profiles {
		if p.matches(plain) || (canonical != plain && p.matches(canonical)) {
			result.apply(p.defaults, false)
		}
	}
	for _, key := range []string{plain, canonical} {
		if ov, ok := overrides[key]; ok {
			result.apply(ov, true)
			break
		}
	}
	if result.IsImageModel {
		// The merged list belongs to this request; reuse its backing storage.
		result.DefaultTools = slices.DeleteFunc(result.DefaultTools, func(tool string) bool {
			return tool != "google_search" && tool != "image_search" && tool != "google_search_and_image_search"
		})
		if result.DefaultTools == nil {
			result.DefaultTools = []string{}
		}
	}
	for key, value := range result.GenerationConfigDefaults {
		result.GenerationConfigDefaults[key] = cloneDefaultValue(value)
	}
	result.SafetySettings = cloneRows(result.SafetySettings)
	return result
}

// Attribute names indexed by wire slot. Slot 14 has two request aliases;
// clearing or locking it must consider both.
var generationAttrsBySlot = map[int][]string{
	1: {"stop_sequences"}, 3: {"max_tokens"}, 4: {"temperature"}, 5: {"top_p"},
	6: {"top_k"}, 7: {"response_mime_type"}, 8: {"response_schema"}, 9: {"presence_penalty"},
	10: {"frequency_penalty"}, 11: {"response_logprobs"}, 12: {"logprobs"},
	13: {"unknown_flag_13"}, 14: {"image_output_mode", "response_modalities"}, 15: {"speech_config"},
	16: {"thinking_config"}, 17: {"media_resolution"}, 18: {"seed"}, 24: {"video_config"},
	26: {"output_resolution"}, 45: {"unknown_flag_45"},
}

// EffectiveGenerationConfigOverrides applies clear semantics.
func EffectiveGenerationConfigOverrides(d Defaults) map[string]any {
	out := make(map[string]any, len(d.GenerationConfigDefaults)+min(len(d.ClearGenerationConfigIndexes), len(generationAttrsBySlot)+1))
	maps.Copy(out, d.GenerationConfigDefaults)
	for _, idx := range d.ClearGenerationConfigIndexes {
		for _, attr := range generationAttrsBySlot[idx] {
			out[attr] = nil
		}
	}
	return out
}

// LockedGenerationConfigOverrides returns values for locked slots.
func LockedGenerationConfigOverrides(d Defaults) map[string]any {
	out := make(map[string]any, min(len(d.LockGenerationConfigIndexes), len(d.GenerationConfigDefaults), len(generationAttrsBySlot)+1))
	for _, idx := range d.LockGenerationConfigIndexes {
		if slices.Contains(d.ClearGenerationConfigIndexes, idx) {
			continue
		}
		for _, attr := range generationAttrsBySlot[idx] {
			if v, ok := d.GenerationConfigDefaults[attr]; ok {
				out[attr] = v
			}
		}
	}
	return out
}

var thinkingLevelOrder = []int{4, 1, 2, 3, 5, 6}

// An empty list rules out discrete levels. A missing or non-list field
// leaves the caller's level unchanged.
func thinkingLevelsFromInfo(info ModelInfo) ([]int, bool) {
	switch list := info["thinkingLevels"].(type) {
	case []int:
		return append([]int(nil), list...), true
	case []any:
		return intSlice(list), true
	default:
		return nil, false
	}
}

// SnapThinkingLevelToSupported snaps a level to the catalog's supported levels.
func SnapThinkingLevelToSupported(model string, level int) (int, bool) {
	levels, ok := thinkingLevelsFromInfo(CachedInfo(model))
	if !ok || slices.Contains(levels, level) {
		return level, true
	}
	pos := slices.Index(thinkingLevelOrder, level)
	best, bestPos := 0, -1
	for i, lv := range thinkingLevelOrder {
		if !slices.Contains(levels, lv) {
			continue
		}
		// Later entries are higher, so replace an equally close match.
		if bestPos < 0 || abs(i-pos) <= abs(bestPos-pos) {
			best, bestPos = lv, i
		}
	}
	return best, bestPos >= 0
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// SnapThinkingWireToModel coerces a wire thinking array to supported levels.
func SnapThinkingWireToModel(model string, wire []any) []any {
	if len(wire) == 0 {
		return wire
	}
	var levelRaw any
	if len(wire) > 3 {
		levelRaw = wire[3]
	}
	if lv, ok := asInt(levelRaw); ok {
		if !slices.Contains(thinkingLevelOrder, lv) {
			return wire
		}
		snapped, ok := SnapThinkingLevelToSupported(model, lv)
		if !ok {
			return nil
		}
		out := append([]any{}, wire...)
		out[3] = snapped
		return out
	}
	info := CachedInfo(model)
	if levels, ok := thinkingLevelsFromInfo(info); !ok || len(levels) != 0 {
		return wire
	}
	// Budget-only thinking models accept an explicit budget or off mode.
	thinking, _ := info["is_thinking_model"].(bool)
	mode, hasMode := asInt(wire[0])
	hasBudget := len(wire) >= 2 && wire[1] != nil
	if thinking && (hasBudget || (hasMode && mode == 0)) {
		return wire
	}
	return nil
}

// BrowserDefaultThinkingWire returns the browser-shaped default thinking wire.
func BrowserDefaultThinkingWire(model string) []any {
	level, _ := asInt(CachedInfo(model)["defaultThinkingLevel"])
	if level <= 0 {
		level = 2
	}
	return []any{1, nil, nil, level}
}

// ModelUnknownFlag13 reads catalog slot 83.
func ModelUnknownFlag13(model string) (int, bool) {
	return asInt(CachedInfo(model)["unknownFlag13"])
}

// ModelUnknownFlag45 reads catalog slot 85.
func ModelUnknownFlag45(model string) (int, bool) {
	return asInt(CachedInfo(model)["unknownFlag45"])
}

// ModelOutputTokenLimit reads the catalog output token limit.
func ModelOutputTokenLimit(model string) (int, bool) {
	return asInt(CachedInfo(model)["outputTokenLimit"])
}

const browserDefaultMaxTokens = 65536

// BrowserDefaultMaxTokens clamps the default output token budget to the
// browser UI default (65536) or the model's catalog outputTokenLimit when
// smaller (e.g. 32768 for gemini-4-carbon).
//
// Note: AI Studio's _b module sends GC[3]=32768 on round 0 only as the first
// chunk of multi-part auto-continuation when capability 91 (GC[45]=1) is set
// and maxOutputTokens > 32768, then resumes with continuationToken (candidate
// field 9 -> request field 17) up to the requested budget (row[85]=1048576 max).
// The UI default itself remains 65536 for models with outputTokenLimit=65536.
func BrowserDefaultMaxTokens(model string) int {
	if limit, ok := ModelOutputTokenLimit(model); ok && limit > 0 && limit < browserDefaultMaxTokens {
		return limit
	}
	return browserDefaultMaxTokens
}

var nativePrefillModels = map[string]bool{
	"gemini-3.1-pro-preview": true, "gemini-pro-latest": true,
	"gemini-3.1-flash-lite": true, "gemini-3-flash-preview": true,
	"gemini-omni-1.1-flash": true, "gemini-nano-banana-2.1": true,
	"gemini-3.1-flash-image": true, "gemini-3.1-flash-lite-image": true,
	"gemini-3-pro-image": true, "gemini-2.5-flash-image": true,
}

// ModelSupportsNativePrefill reports whether assistant prefill is accepted.
func ModelSupportsNativePrefill(model string) bool {
	name := NormalizeModelName(model)
	if name == "" {
		return false
	}
	if strings.HasPrefix(name, "gemma-") || nativePrefillModels[name] {
		return true
	}
	canonical := CanonicalizeModelAlias(model)
	return canonical != name && (strings.HasPrefix(canonical, "gemma-") || nativePrefillModels[canonical])
}

// IsTTSModel reports whether the model identifier denotes a text-to-speech model.
func IsTTSModel(model string) bool {
	return strings.Contains(NormalizeModelName(model), "tts")
}
