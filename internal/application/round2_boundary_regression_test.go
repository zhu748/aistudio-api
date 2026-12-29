package application

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"aistudioapi/internal/wire"
)

func TestJSONBodyDoesNotReplaceUnpairedSurrogates(t *testing.T) {
	for _, body := range []string{
		`{"contents":[{"parts":[{"text":"bad\ud800x"}]}]}`,
		`{"contents":[{"parts":[{"text":"bad\udfff"}]}]}`,
	} {
		if _, err := ParseGeminiRequest("gemini-4-argon", []byte(body)); err == nil {
			t.Errorf("native request accepted an unpaired surrogate: %s", body)
		}
		if _, err := ParseRawMap([]byte(body)); err == nil {
			t.Errorf("compat request accepted an unpaired surrogate: %s", body)
		}
	}
	// The escaped backslash is literal text, not an unpaired surrogate.
	body := []byte(`{"contents":[{"parts":[{"text":"\ud83d\ude00\\ud800"}]}]}`)
	req, err := ParseGeminiRequest("gemini-4-argon", body)
	if err != nil {
		t.Fatal(err)
	}
	if got := pickString(req.Contents[0].Parts[0], "text"); got != "😀\\ud800" {
		t.Fatalf("valid paired surrogate or literal escape changed: %q", got)
	}
}

func TestAsIntRejectsOutOfRangeNumbers(t *testing.T) {
	upper := math.Ldexp(1, strconv.IntSize-1)
	for _, n := range []any{upper, -upper * 2, json.Number("9223372036854775808"), json.Number("-9223372036854775809"), json.Number("1e100"), json.Number("-9223372036854775809.0"), json.Number("1.0000000000000000001"), json.Number("1e-10000"), json.Number("1e2147483647"), json.Number("1e9999999999999999999999")} {
		if got, ok := AsInt(n); ok {
			t.Errorf("unrepresentable number %v was converted to %d", n, got)
		}
	}
	for _, tc := range []struct {
		v    any
		want int
	}{
		{int64(-7), -7},
		{json.Number("1.0e3"), 1000},
		{json.Number("1.20e1"), 12},
		{json.Number("-0.0e-999"), 0},
		{float64(-upper), math.MinInt},
		{json.Number(strconv.Itoa(math.MinInt) + ".00"), math.MinInt},
		{json.Number(strconv.Itoa(math.MaxInt) + ".00"), math.MaxInt},
	} {
		if got, ok := AsInt(tc.v); !ok || got != tc.want {
			t.Errorf("number %v: %d, %t; want %d", tc.v, got, ok, tc.want)
		}
	}
	if strconv.IntSize == 64 {
		for _, n := range []json.Number{"9007199254740993.0", "9007199254740993e0", "90071992547409930e-1"} {
			if got, ok := AsInt(n); !ok || int64(got) != 9007199254740993 {
				t.Errorf("integer %s silently rounded to %d", n, got)
			}
		}
	}
}

func TestCompatRequestIntegerCoercionDoesNotRound(t *testing.T) {
	for _, number := range []string{"1.0000000000000000001", "1e-10000", "-9223372036854775809.0"} {
		req, err := ParseRawMap([]byte(`{"model":"gemini-4-argon","messages":[{"role":"user","content":"hi"}],"max_tokens":` + number + `}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := NormalizeGenerationShape(req, ChatCompletionShape); err == nil {
			t.Errorf("accepted rounded max_tokens=%s", number)
		}
	}
	if strconv.IntSize == 64 {
		req, err := ParseRawMap([]byte(`{"model":"gemini-4-argon","messages":[{"role":"user","content":"hi"}],"seed":9007199254740993e0}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := NormalizeGenerationShape(req, ChatCompletionShape); err != nil {
			t.Fatal(err)
		}
		if n, ok := AsInt(req["seed"]); !ok || int64(n) != 9007199254740993 {
			t.Fatalf("seed changed during compatibility normalization: %v", req["seed"])
		}
	}
}

func TestOutToolAssemblerDistinguishesCallAndResponseWithSameID(t *testing.T) {
	asm := NewOutToolAssembler()
	parts := []OutPart{
		{Part: map[string]any{"functionCall": map[string]any{"id": "a", "name": "lookup", "args": map[string]any{}}}},
		{Part: map[string]any{"functionCall": map[string]any{"id": "a", "name": "lookup", "args": map[string]any{"x": 1}}}},
		{Part: map[string]any{"text": "between"}},
		{Part: map[string]any{"functionResponse": map[string]any{"id": "a", "name": "lookup", "response": map[string]any{"result": 2}}}},
		{Part: map[string]any{"text": "after"}},
	}
	if got := asm.Feed(parts); len(got) != 0 {
		t.Fatalf("tool turn emitted before confirmation: %+v", got)
	}
	got := asm.Finish(wire.FinishStop, true)
	if len(got) != 4 || pickMap(got[0].Part, "functionCall") == nil ||
		pickMap(pickMap(got[0].Part, "functionCall"), "args")["x"] != 1 ||
		got[1].Part["text"] != "between" ||
		pickMap(got[2].Part, "functionResponse") == nil || got[3].Part["text"] != "after" {
		t.Fatalf("call was replaced by its response or output reordered: %+v", got)
	}
}
