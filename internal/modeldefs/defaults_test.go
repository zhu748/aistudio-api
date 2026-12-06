package modeldefs

import (
	"os"
	"path/filepath"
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
