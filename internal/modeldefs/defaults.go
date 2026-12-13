// Package modeldefs implements model profile defaults and thinking-level coercion.
package modeldefs

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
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
	SpecifiedFields              map[string]bool
}

// Apply profiles in order into one request-owned result. Profile lists are
// additive, while an explicit model entry may replace them with an empty list.
func (d *Defaults) apply(other Defaults, override bool) {
	if d.GenerationConfigDefaults == nil {
		d.GenerationConfigDefaults = make(map[string]any, len(other.GenerationConfigDefaults))
	}
	if d.SpecifiedFields == nil {
		d.SpecifiedFields = make(map[string]bool, len(other.SpecifiedFields))
	}
	maps.Copy(d.GenerationConfigDefaults, other.GenerationConfigDefaults)
	maps.Copy(d.SpecifiedFields, other.SpecifiedFields)
	if other.SpecifiedFields["drop_unsupported_params"] {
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
	if other.SpecifiedFields["is_image_model"] {
		d.IsImageModel = other.IsImageModel
	}
	if other.SpecifiedFields["default_tools"] {
		d.DefaultTools = slices.Clone(other.DefaultTools)
	}
	if other.SpecifiedFields["clear_generation_config_indexes"] {
		d.ClearGenerationConfigIndexes = slices.Clone(other.ClearGenerationConfigIndexes)
	}
	if other.SpecifiedFields["lock_generation_config_indexes"] {
		d.LockGenerationConfigIndexes = slices.Clone(other.LockGenerationConfigIndexes)
	}
	if other.SpecifiedFields["safety_settings"] {
		d.SafetySettings = other.SafetySettings
	}
	if other.SpecifiedFields["disable_safety_settings"] {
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
	defaults Defaults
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
	cacheMu           sync.Mutex
	cachedRev         string
	cachedProf        []profile
	cachedOver        map[string]Defaults
	cachedTopDrop     bool
	cachedTopDropSpec bool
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

func parseProfiles(snapshot config.Snapshot) ([]profile, map[string]Defaults, bool, bool) {
	rev := snapshot.Revision
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if rev != "" && cachedRev == rev {
		return cachedProf, cachedOver, cachedTopDrop, cachedTopDropSpec
	}
	md, _ := snapshot.Document["model_defaults"].(map[string]any)
	drop, topDropSpec := md["drop_unsupported_params"]
	topDrop := boolField(drop)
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
	overrides := map[string]Defaults{}
	if models, ok := md["models"].(map[string]any); ok {
		for key, spelling := range ConfiguredModelKeys(models) {
			if mm, ok := models[spelling].(map[string]any); ok {
				overrides[key] = defaultsFromMapping(mm)
			}
		}
	}
	if rev != "" {
		cachedProf, cachedOver, cachedRev = profiles, overrides, rev
		cachedTopDrop, cachedTopDropSpec = topDrop, topDropSpec
	}
	return profiles, overrides, topDrop, topDropSpec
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

func defaultsFromMapping(m map[string]any) Defaults {
	d := Defaults{SpecifiedFields: map[string]bool{}}
	if v, ok := m["is_image_model"]; ok {
		d.IsImageModel = boolField(v)
		d.SpecifiedFields["is_image_model"] = true
	}
	if v, ok := m["default_tools"]; ok {
		d.DefaultTools = stringSlice(v)
		d.SpecifiedFields["default_tools"] = true
	}
	if v, ok := m["generation_config_defaults"]; ok {
		if mm, ok := v.(map[string]any); ok {
			d.GenerationConfigDefaults = coerceGenerationDefaults(mm)
		}
		d.SpecifiedFields["generation_config_defaults"] = true
	}
	if v, ok := m["clear_generation_config_indexes"]; ok {
		d.ClearGenerationConfigIndexes = intSlice(v)
		d.SpecifiedFields["clear_generation_config_indexes"] = true
	}
	if v, ok := m["lock_generation_config_indexes"]; ok {
		d.LockGenerationConfigIndexes = intSlice(v)
		d.SpecifiedFields["lock_generation_config_indexes"] = true
	}
	if v, ok := m["safety_settings"]; ok {
		d.SafetySettings = coerceSafetySettings(v)
		d.SpecifiedFields["safety_settings"] = true
	}
	if v, ok := m["disable_safety_settings"]; ok {
		d.DisableSafetySettings = boolField(v)
		d.SpecifiedFields["disable_safety_settings"] = true
	}
	if v, ok := m["drop_unsupported_params"]; ok {
		d.DropUnsupportedParams = boolField(v)
		d.SpecifiedFields["drop_unsupported_params"] = true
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
	level := 0
	levelOff := false
	budget := -1
	mode := 1
	if lv, ok := thinkingLevelFromValue(mm["level"]); ok {
		level = lv
		if lv == 0 {
			levelOff = true
		}
	}
	if b, ok := asInt(mm["budget"]); ok {
		budget = b
	} else if b, ok := asInt(mm["thinking_budget"]); ok {
		budget = b
	}
	if m, ok := asInt(mm["mode"]); ok {
		mode = m
	} else if levelOff {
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

// ResolveDefaults resolves defaults for a model.
func ResolveDefaults(model string) Defaults {
	return ResolveDefaultsFrom(config.Read(), model)
}

// ResolveDefaultsFrom resolves a model against the given config revision.
func ResolveDefaultsFrom(snapshot config.Snapshot, model string) Defaults {
	profiles, overrides, topDrop, topDropSpec := parseProfiles(snapshot)
	plain := NormalizeModelName(model)
	canonical := CanonicalizeModelAlias(model)
	result := Defaults{}
	if topDropSpec {
		result.DropUnsupportedParams = topDrop
		result.SpecifiedFields = map[string]bool{"drop_unsupported_params": true}
	}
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
		allowed := map[string]bool{"google_search": true, "image_search": true, "google_search_and_image_search": true}
		filtered := make([]string, 0, len(result.DefaultTools))
		for _, t := range result.DefaultTools {
			if allowed[t] {
				filtered = append(filtered, t)
			}
		}
		result.DefaultTools = filtered
	}
	return result
}

// GenerationConfigIndexByAttr maps attribute names to wire slots.
var GenerationConfigIndexByAttr = map[string]int{
	"stop_sequences": 1, "max_tokens": 3, "temperature": 4, "top_p": 5, "top_k": 6,
	"response_mime_type": 7, "response_schema": 8, "presence_penalty": 9,
	"frequency_penalty": 10, "response_logprobs": 11, "logprobs": 12,
	"unknown_flag_13": 13, "unknown_flag_45": 45, "image_output_mode": 14,
	"response_modalities": 14, "thinking_config": 16, "media_resolution": 17,
	"seed": 18, "speech_config": 15, "video_config": 24, "output_resolution": 26,
}

// EffectiveGenerationConfigOverrides applies clear semantics.
func EffectiveGenerationConfigOverrides(d Defaults) map[string]any {
	out := map[string]any{}
	for k, v := range d.GenerationConfigDefaults {
		out[k] = v
	}
	for _, idx := range d.ClearGenerationConfigIndexes {
		for attr, slot := range GenerationConfigIndexByAttr {
			if slot == idx {
				out[attr] = nil
			}
		}
	}
	return out
}

// LockedGenerationConfigOverrides returns values for locked slots.
func LockedGenerationConfigOverrides(d Defaults) map[string]any {
	out := map[string]any{}
	for _, idx := range d.LockGenerationConfigIndexes {
		if slices.Contains(d.ClearGenerationConfigIndexes, idx) {
			continue
		}
		for attr, slot := range GenerationConfigIndexByAttr {
			if slot == idx {
				if v, ok := d.GenerationConfigDefaults[attr]; ok {
					out[attr] = v
				}
			}
		}
	}
	return out
}

var thinkingLevelOrder = []int{4, 1, 2, 3, 5, 6}

func thinkingLevelsFromInfo(info ModelInfo) ([]int, bool) {
	raw, exists := info["thinkingLevels"]
	if !exists || raw == nil {
		return nil, false
	}
	switch list := raw.(type) {
	case []int:
		return append([]int(nil), list...), true
	case []any:
		out := make([]int, 0, len(list))
		for _, x := range list {
			if n, ok := asInt(x); ok {
				out = append(out, n)
			}
		}
		return out, true
	}
	return nil, false
}

// SnapThinkingLevelToSupported snaps a level to the catalog's supported levels.
func SnapThinkingLevelToSupported(model string, level int) (int, bool) {
	info := CachedInfo(model)
	if info == nil {
		return level, true
	}
	levels, ok := thinkingLevelsFromInfo(info)
	if !ok {
		return level, true
	}
	supported := map[int]bool{}
	for _, n := range levels {
		supported[n] = true
	}
	if len(supported) == 0 {
		return 0, false
	}
	if supported[level] {
		return level, true
	}
	pos := slices.Index(thinkingLevelOrder, level)
	best, bestPos := 0, -1
	for i, lv := range thinkingLevelOrder {
		if !supported[lv] {
			continue
		}
		if bestPos < 0 || abs(i-pos) < abs(bestPos-pos) || (abs(i-pos) == abs(bestPos-pos) && i > bestPos) {
			best, bestPos = lv, i
		}
	}
	if bestPos >= 0 {
		return best, true
	}
	return 0, false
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
		if _, known := map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: true}[lv]; !known {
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
	// Preserve explicit thinking-budget wire ([1, budget]) or explicit off ([0])
	// on budget-capable thinking models that do not advertise discrete levels.
	hasExplicitBudget := len(wire) >= 2 && wire[1] != nil
	explicitOff := false
	if m, ok := asInt(wire[0]); ok && m == 0 {
		explicitOff = true
	}
	info := CachedInfo(model)
	if info != nil {
		if levels, ok := thinkingLevelsFromInfo(info); ok && len(levels) == 0 {
			if hasExplicitBudget || explicitOff {
				if isThinking, _ := info["is_thinking_model"].(bool); isThinking {
					return wire
				}
			}
			return nil
		}
	}
	return wire
}

// BrowserDefaultThinkingWire returns the browser-shaped default thinking wire.
func BrowserDefaultThinkingWire(model string) []any {
	level := 2
	if info := CachedInfo(model); info != nil {
		if n, ok := asInt(info["defaultThinkingLevel"]); ok && n > 0 {
			level = n
		}
	}
	return []any{1, nil, nil, level}
}

// ModelUnknownFlag13 reads catalog slot 83.
func ModelUnknownFlag13(model string) (int, bool) {
	info := CachedInfo(model)
	if info == nil {
		return 0, false
	}
	if n, ok := asInt(info["unknownFlag13"]); ok {
		return n, true
	}
	return 0, false
}

// ModelUnknownFlag45 reads catalog slot 85.
func ModelUnknownFlag45(model string) (int, bool) {
	info := CachedInfo(model)
	if info == nil {
		return 0, false
	}
	if n, ok := asInt(info["unknownFlag45"]); ok {
		return n, true
	}
	return 0, false
}

// ModelOutputTokenLimit reads the catalog output token limit.
func ModelOutputTokenLimit(model string) (int, bool) {
	info := CachedInfo(model)
	if info == nil {
		return 0, false
	}
	if n, ok := asInt(info["outputTokenLimit"]); ok {
		return n, true
	}
	return 0, false
}

const browserDefaultMaxTokens = 65536

// BrowserDefaultMaxTokens clamps the default output token budget.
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

// EnsureStaticCatalogFile is a debug helper for operators.
func EnsureStaticCatalogFile(path string) error {
	return os.WriteFile(path, staticModelsJSON, 0o644)
}
