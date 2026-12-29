package modeldefs

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"aistudioapi/internal/config"
)

type stubProvider map[string]ModelInfo

func (s stubProvider) GetCachedModelInfo(model string) ModelInfo {
	return s[NormalizeModelName(model)]
}

func TestCoerceThinkingConfigOffSetsModeZero(t *testing.T) {
	for _, lv := range []string{"off", "none", "disabled"} {
		wire := coerceThinkingConfig(map[string]any{"level": lv})
		if len(wire) == 0 || wire[0] != 0 {
			t.Fatalf("level=%q encoded as %#v, want mode=0 ([0])", lv, wire)
		}
	}
	wire := coerceThinkingConfig(map[string]any{"level": "HIGH"})
	if len(wire) != 4 || wire[0] != 1 || wire[3] != 3 {
		t.Fatalf("level=HIGH encoded as %#v, want [1 nil nil 3]", wire)
	}
}

func TestSnapThinkingWirePreservesBudgetOnThinkingBudgetModel(t *testing.T) {
	SetInfoProvider(stubProvider{
		"gemini-budget-only": {
			"id":                "gemini-budget-only",
			"thinkingLevels":    []int{},
			"is_thinking_model": true,
		},
		"gemini-non-thinking": {
			"id":                "gemini-non-thinking",
			"thinkingLevels":    []int{},
			"is_thinking_model": false,
		},
	})
	defer SetInfoProvider(nil)

	budgetWire := []any{1, 4096}
	if got := SnapThinkingWireToModel("gemini-budget-only", budgetWire); len(got) != 2 || got[1] != 4096 {
		t.Fatalf("expected budget wire preserved, got %#v", got)
	}
	if got := SnapThinkingWireToModel("gemini-non-thinking", budgetWire); got != nil {
		t.Fatalf("expected non-thinking model to clear thinking wire, got %#v", got)
	}
}

func TestResolveDefaultsCaseInsensitiveProfilesAndTopLevelDrop(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlText := `
model_defaults:
  drop_unsupported_params: true
  profiles:
    - name: custom_upper
      match:
        prefixes: ["Gemini-Custom-"]
      generation_config_defaults:
        temperature: 0.7
`
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()

	d := ResolveDefaults("models/gemini-custom-pro")
	if !d.DropUnsupportedParams {
		t.Fatal("expected top-level drop_unsupported_params=true to apply")
	}
	if d.GenerationConfigDefaults["temperature"] != 0.7 {
		t.Fatalf("expected case-insensitive prefix match, got %#v", d.GenerationConfigDefaults)
	}
}

func TestStaticLookupRetainsFirstMatchAndLivePriority(t *testing.T) {
	seen := make(map[string]bool)
	for _, entry := range StaticModels() {
		id := entry["id"].(string)
		for _, name := range append([]string{id}, stringSlice(entry["aliases"])...) {
			if seen[name] {
				continue
			}
			seen[name] = true
			got := CachedInfo("models/" + name)
			if !reflect.DeepEqual(got, entry) || CanonicalizeModelAlias(name) != id {
				t.Fatalf("first match changed for %q: got %v, want %v", name, got["id"], id)
			}
		}
	}
	SetInfoProvider(stubProvider{"omni-featured": {"id": "models/live-id"}})
	defer SetInfoProvider(nil)
	if got := CanonicalizeModelAlias("omni-featured"); got != "live-id" {
		t.Fatalf("live alias = %q", got)
	}
	if got := CanonicalizeModelAlias("models/Unknown-Fixture"); got != "unknown-fixture" {
		t.Fatalf("unknown name = %q", got)
	}
}

func BenchmarkStaticCanonicalName(b *testing.B) {
	for _, model := range []string{"omni-featured", "unknown-fixture"} {
		b.Run(model, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				CanonicalizeModelAlias(model)
			}
		})
	}
}

func TestResolveDefaultsMatchesPanelOnDuplicateModelNames(t *testing.T) {
	doc, err := config.ParseYAML([]byte(`model_defaults:
  models:
    custom: {generation_config_defaults: {max_tokens: 9}}
    models/Custom: {generation_config_defaults: {max_tokens: 10}}
    models/Other: {generation_config_defaults: {max_tokens: 22}}
    Other: {generation_config_defaults: {max_tokens: 23}}
    fallback: null
    models/Fallback: {generation_config_defaults: {max_tokens: 24}}
`))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 64 {
		// Rebuild for distinct revisions rather than reusing the first map iteration.
		snapshot := config.Snapshot{Document: doc, Revision: strconv.Itoa(i)}
		for name, want := range map[string]int{"models/Custom": 9, "other": 23, "fallback": 24} {
			got := ResolveDefaultsFrom(snapshot, name).GenerationConfigDefaults["max_tokens"]
			if got != want {
				t.Fatalf("model %s: used %v, want the panel's %d", name, got, want)
			}
		}
	}
}

func TestResolveDefaultsMergeOrderAndResultIsolation(t *testing.T) {
	doc, err := config.ParseYAML([]byte(`model_defaults:
  drop_unsupported_params: true
  profiles:
    - match: {prefixes: [sample-]}
      default_tools: [a, b, a]
      generation_config_defaults: {max_tokens: 10, top_k: 2}
      clear_generation_config_indexes: [3, 6, 3]
      lock_generation_config_indexes: [4, 5]
    - match: {contains: [test]}
      default_tools: [c, a]
      generation_config_defaults: {max_tokens: 20}
      clear_generation_config_indexes: [6, 9]
      lock_generation_config_indexes: [5, 8]
      drop_unsupported_params: false
  models:
    sample-test:
      generation_config_defaults: {top_k: 8}
      lock_generation_config_indexes: []
`))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := config.Snapshot{Document: doc, Revision: "merge"}
	for range 2 {
		d := ResolveDefaultsFrom(snapshot, "sample-test")
		if d.DropUnsupportedParams ||
			!reflect.DeepEqual(d.DefaultTools, []string{"a", "b", "c"}) ||
			!reflect.DeepEqual(d.ClearGenerationConfigIndexes, []int{3, 6, 9}) ||
			!reflect.DeepEqual(d.LockGenerationConfigIndexes, []int{}) ||
			!reflect.DeepEqual(d.GenerationConfigDefaults, map[string]any{"max_tokens": 20, "top_k": 8}) {
			t.Fatalf("merged defaults = %+v", d)
		}
		d.DefaultTools[0] = "edited"
		d.ClearGenerationConfigIndexes[0] = 99
		d.GenerationConfigDefaults["max_tokens"] = 0
	}
}

func TestModelOverridesDistinguishOmittedAndResetFields(t *testing.T) {
	doc, err := config.ParseYAML([]byte(`model_defaults:
  profiles:
    - match: {prefixes: [demo-]}
      is_image_model: true
      default_tools: [google_search]
      generation_config_defaults: {top_k: 7}
      clear_generation_config_indexes: [4]
      lock_generation_config_indexes: [6]
      safety_settings: {hate: block_low_and_above}
      disable_safety_settings: true
      drop_unsupported_params: true
  models:
    demo-a: {is_image_model: false, clear_generation_config_indexes: null, safety_settings: null, drop_unsupported_params: false}
    demo-b: {default_tools: [], generation_config_defaults: null, lock_generation_config_indexes: [], disable_safety_settings: false}
`))
	if err != nil {
		t.Fatal(err)
	}
	s := config.Snapshot{Document: doc, Revision: "model-resets"}
	for model, want := range map[string]Defaults{
		"demo-a": {DefaultTools: []string{"google_search"}, LockGenerationConfigIndexes: []int{6}, DisableSafetySettings: true},
		"demo-b": {IsImageModel: true, DefaultTools: []string{}, ClearGenerationConfigIndexes: []int{4}, LockGenerationConfigIndexes: []int{},
			SafetySettings: [][]any{{nil, nil, 8, 1}}, DropUnsupportedParams: true},
	} {
		want.GenerationConfigDefaults = map[string]any{"top_k": 7}
		if got := ResolveDefaultsFrom(s, model); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %+v, want %+v", model, got, want)
		}
	}
}

func BenchmarkResolveDefaultsFrom(b *testing.B) {
	b.Setenv("AISTUDIO_CONFIG_FILE", "../config/defaults.yaml")
	config.Invalidate()
	b.Cleanup(config.Invalidate)
	snapshot := config.Read()
	for _, name := range []string{"gemini-fixture", "gemini-fixture-image"} {
		b.Run(name, func(b *testing.B) {
			if ResolveDefaultsFrom(snapshot, name).GenerationConfigDefaults["max_tokens"] != 65536 {
				b.Fatal("profile not matched")
			}
			b.ReportAllocs()
			for b.Loop() {
				ResolveDefaultsFrom(snapshot, name)
			}
		})
	}
}

func TestUnversionedSnapshotsDoNotShareResolvedProfiles(t *testing.T) {
	for _, value := range []bool{true, false} {
		s := config.Snapshot{Document: map[string]any{"model_defaults": map[string]any{"drop_unsupported_params": value}}}
		if d := ResolveDefaultsFrom(s, "sample"); d.DropUnsupportedParams != value {
			t.Fatalf("used another snapshot's setting, expected %t", value)
		}
	}
}

func TestCatalogThinkingFallbacks(t *testing.T) {
	SetInfoProvider(stubProvider{
		"unspecified": {"thinkingLevels": nil},
		"none":        {"thinkingLevels": []any{}},
		"budget":      {"thinkingLevels": []int(nil), "is_thinking_model": true},
		"mixed":       {"thinkingLevels": []any{3.0, nil, "2", 2.5, 1}},
	})
	defer SetInfoProvider(nil)

	medium := []any{1, nil, nil, 2}
	for _, tc := range []struct {
		model    string
		in, want []any
	}{
		{"unspecified", medium, medium},
		{"none", medium, nil},
		{"none", []any{1, nil, nil, 7}, []any{1, nil, nil, 7}},
		{"budget", []any{nil}, nil},
		{"budget", []any{0}, []any{0}},
		{"budget", []any{1, 0}, []any{1, 0}},
		{"mixed", medium, []any{1, nil, nil, 3}}, // Equal distance: prefer higher.
	} {
		if got := SnapThinkingWireToModel(tc.model, tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s %v: got %v, want %v", tc.model, tc.in, got, tc.want)
		}
	}
	if medium[3] != 2 {
		t.Fatal("modified caller's level")
	}
}

func TestGemini4AndHeliumMaxTokenClampAndThinkingLevels(t *testing.T) {
	SetInfoProvider(stubProvider{
		"gemini-helium":    {"outputTokenLimit": 65536, "unknownFlag45": 1, "thinkingLevels": []int{4, 1, 2, 3, 6}},
		"gemini-4-carbon":  {"outputTokenLimit": 32768, "unknownFlag45": 1, "thinkingLevels": []int{1, 2, 3}},
		"gemini-3.8-flash": {"outputTokenLimit": 65536, "thinkingLevels": []int{1, 2, 3}},
		"gemini-short":     {"outputTokenLimit": 8192, "unknownFlag45": 1},
	})
	defer SetInfoProvider(nil)

	if got := BrowserDefaultMaxTokens("gemini-helium"); got != 65536 {
		t.Fatalf("gemini-helium default max tokens = %d, want 65536", got)
	}
	if got := BrowserDefaultMaxTokens("gemini-4-carbon"); got != 32768 {
		t.Fatalf("gemini-4-carbon default max tokens = %d, want 32768", got)
	}
	if got := BrowserDefaultMaxTokens("gemini-3.8-flash"); got != 65536 {
		t.Fatalf("gemini-3.8-flash default max tokens = %d, want 65536", got)
	}
	if got := BrowserDefaultMaxTokens("gemini-short"); got != 8192 {
		t.Fatalf("gemini-short default max tokens = %d, want 8192", got)
	}
	if lv, ok := SnapThinkingLevelToSupported("gemini-helium", 6); !ok || lv != 6 {
		t.Fatalf("gemini-helium level 6 = (%d, %v), want (6, true)", lv, ok)
	}
	if lv, ok := SnapThinkingLevelToSupported("gemini-helium", 5); !ok || lv != 6 {
		t.Fatalf("gemini-helium level 5 snapped = (%d, %v), want (6, true)", lv, ok)
	}
	if got := coerceThinkingConfig(map[string]any{"level": "xhigh"}); !reflect.DeepEqual(got, []any{1, nil, nil, 6}) {
		t.Fatalf("xhigh wire = %#v, want [1 nil nil 6]", got)
	}
	if got := coerceThinkingConfig(map[string]any{"level": "max"}); !reflect.DeepEqual(got, []any{1, nil, nil, 6}) {
		t.Fatalf("max wire = %#v, want [1 nil nil 6]", got)
	}
}

func TestResolvedNestedDefaultsOwnTheirValues(t *testing.T) {
	doc, err := config.ParseYAML([]byte(`model_defaults:
  profiles:
    - match: {prefixes: [isolated-]}
      generation_config_defaults:
        stop_sequences: [end]
        speech_config: [[[voice]]]
`))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := config.Snapshot{Document: doc, Revision: "nested-isolation"}
	first := ResolveDefaultsFrom(snapshot, "isolated-a")
	first.GenerationConfigDefaults["stop_sequences"].([]any)[0] = "edited"
	first.GenerationConfigDefaults["speech_config"].([]any)[0].([]any)[0].([]any)[0] = "changed"
	second := ResolveDefaultsFrom(snapshot, "isolated-b")
	if got := second.GenerationConfigDefaults["stop_sequences"].([]any)[0]; got != "end" {
		t.Errorf("mutating result changed the next request's stop sequence: %v", got)
	}
	if got := second.GenerationConfigDefaults["speech_config"].([]any)[0].([]any)[0].([]any)[0]; got != "voice" {
		t.Errorf("mutating result changed the next request's voice: %v", got)
	}
}

func BenchmarkGenerationOverrideProjection(b *testing.B) {
	d := Defaults{
		GenerationConfigDefaults: map[string]any{
			"max_tokens": 4096, "temperature": .4, "top_p": .95, "thinking_config": []any{1, nil, nil, 3},
			"response_modalities": []any{1, 2}, "speech_config": []any{[]any{"fixture"}}, "seed": 17,
		},
		ClearGenerationConfigIndexes: []int{8, 11, 12, 14, 45},
		LockGenerationConfigIndexes:  []int{3, 4, 5, 14, 15, 16, 18},
	}
	b.ReportAllocs()
	for b.Loop() {
		a := EffectiveGenerationConfigOverrides(d)
		l := LockedGenerationConfigOverrides(d)
		if len(a) != 12 || len(l) != 6 {
			b.Fatalf("unexpected results: effective=%v locked=%v", a, l)
		}
	}
}

func TestGenerationOverrideProjectionPreservesAliasesAndClearPriority(t *testing.T) {
	d := Defaults{
		GenerationConfigDefaults:     map[string]any{"max_tokens": 12, "image_output_mode": []any{2}, "response_modalities": []any{1, 2}},
		ClearGenerationConfigIndexes: []int{3, 999},
		LockGenerationConfigIndexes:  []int{3, 14, 26, 999},
	}
	want := map[string]any{"max_tokens": nil, "image_output_mode": []any{2}, "response_modalities": []any{1, 2}}
	if got := EffectiveGenerationConfigOverrides(d); !reflect.DeepEqual(got, want) {
		t.Fatalf("clear precedence: got %v, want %v", got, want)
	}
	delete(want, "max_tokens")
	if got := LockedGenerationConfigOverrides(d); !reflect.DeepEqual(got, want) {
		t.Fatalf("locked aliases: got %v, want %v", got, want)
	}
	d.ClearGenerationConfigIndexes = []int{14}
	want = map[string]any{"max_tokens": 12, "image_output_mode": nil, "response_modalities": nil}
	if got := EffectiveGenerationConfigOverrides(d); !reflect.DeepEqual(got, want) {
		t.Fatalf("clear both slot-14 aliases: got %v, want %v", got, want)
	}
}
