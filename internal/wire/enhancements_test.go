package wire

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"aistudioapi/internal/config"
)

func TestApplyHideNativeThinking(t *testing.T) {
	// Preserves thinking level while turning mode=1 to 0, without mutating input.
	in := []any{nil, nil, nil, 65536, 1.0, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{1, nil, nil, 3}}
	got := applyHideNativeThinking(in)
	origTC := in[GCThinkingConfig].([]any)
	if origTC[0] != 1 {
		t.Fatalf("input slice mutated: %#v", origTC)
	}
	gotTC := got[GCThinkingConfig].([]any)
	if !reflect.DeepEqual(gotTC, []any{0, nil, nil, 3}) {
		t.Fatalf("got thinking config %#v, want [0 nil nil 3]", gotTC)
	}

	// Removes gc[16] and trims trailing nils when only mode=1 is present.
	onlyMode := []any{nil, nil, nil, 4096, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{1}}
	trimmed := applyHideNativeThinking(onlyMode)
	if len(trimmed) != 4 || trimmed[3] != 4096 {
		t.Fatalf("trimmed = %#v, want length 4 ending in 4096", trimmed)
	}

	// Leaves mode=0 and absent thinking config unchanged.
	alreadyHidden := []any{nil, nil, nil, 4096, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{0, nil, nil, 2}}
	if out := applyHideNativeThinking(alreadyHidden); !reflect.DeepEqual(out[GCThinkingConfig], alreadyHidden[GCThinkingConfig]) {
		t.Fatalf("already hidden altered: %#v", out[GCThinkingConfig])
	}
}

func TestEncodeRespectsHideNativeThinkingConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("enhancements:\n  hide_native_thinking:\n    enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	gc := &GenerationConfig{Values: []any{nil, nil, nil, 8192, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{1, nil, nil, 3}}}
	req := &Request{
		Model:            "gemini-4-neon",
		Contents:         []*Content{{Role: "user", Parts: []*Part{{Text: ptr("hi")}}}},
		GenerationConfig: gc,
	}
	encoded := Encode(req)
	if want := `[0,null,null,3]`; !contains(encoded, want) {
		t.Fatalf("encoded = %s, want substring %s", encoded, want)
	}
	if gc.Values[GCThinkingConfig].([]any)[0] != 1 {
		t.Fatal("Encode mutated caller GenerationConfig")
	}
}

func ptr(s string) *string { return &s }

func contains(s, sub string) bool {
	return len(sub) == 0 || len(s) >= len(sub) && indexString(s, sub) >= 0
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
