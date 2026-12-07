package application

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"aistudioapi/internal/streaming"
	"aistudioapi/internal/wire"
)

// To rerun both real implementations, check out the Python baseline with its
// runtime dependencies, then set AISTUDIO_PYTHON_BASELINE to that tree.
// No accounts, signer, HTTP sessions, or real upstream endpoints are involved.
func TestPythonReferenceNativeParity(t *testing.T) {
	path := os.Getenv("AISTUDIO_PYTHON_BASELINE")
	if path == "" {
		path = os.Getenv("AISTUDIO_TEST_PYTHON_BASELINE")
	}
	if path == "" {
		t.Skip("optional Python baseline checkout")
	}
	root, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("testdata/native_python_reference.py")
	if err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		Kind string `json:"kind"`
		Body string `json:"body"`
	}
	var cases []fixture
	for _, s := range []string{"[]", "null", "{} trailing", "{} []", "{}\r[]", "{}\u2028[]", "\u3000)]}'\x1c null \u2029", ")]}'\n{bad}\n1\r\n{} trailing\n \u00a0[2]\u2028\n", "{}\n{bad}\n[]"} {
		cases = append(cases, fixture{"frame", s})
	}
	for _, s := range []string{`\`, `\uD`, `\uD83D`, `\uD83D\`, `\uD83D\u`, `\uD83D\uD`, `\uD83D\uDE4`, `\uD83D\uDE42`, `\uD83D\u0`, `\uD83D\uD8`, `\uD83D\uA04`, `\\uD800`} {
		cases = append(cases, fixture{"eof", `[[[[[[[[null,"visible` + s})
	}
	const outer = `[{"parts":[{"text":"outer"}]}]`
	for _, extra := range []string{`"x":true`, `"generationConfig":{"candidateCount":2}`, `"generationConfig":{"candidate_count":2.0}`, `"generationConfig":{"candidateCount":"2"}`,
		`"generationConfig":{"responseSchema":[3],"responseJsonSchema":{}}`, `"generationConfig":{"responseJsonSchema":false}`, `"generationConfig":{"response_json_schema":[]}`,
		`"cachedContent":"prompt/ref"`, `"cachedContent":null,"cached_content":"prompt/ref"`, `"cachedContent":"  "`,
		`"tools":[{"functionDeclaration":{"name":"f","response":{"type":"OBJECT"}}}]`, `"tools":[{"function_declaration":{"function":{"name":"f"}}}]`,
		`"tools":[{"fileSearch":{}}]`, `"tools":[{"fileSearch":{"fileSearchStoreNames":["local"]}}]`,
		`"toolConfig":{"includeServerSideToolInvocations":true}`, `"toolConfig":{"includeServerSideToolInvocations":false,"include_server_side_tool_invocations":true}`,
		`"system_instruction":{"parts":[{"videoMetadata":{"fps":1}}]}`,
	} {
		gen := `{"contents":[{"parts":[{"text":"inner"}]}],` + extra + `}`
		for _, kind := range []string{"generate", "count"} {
			for _, body := range []string{gen, `{"generateContentRequest":` + gen + `}`, `{"contents":` + outer + `,"generate_content_request":` + gen + `}`} {
				cases = append(cases, fixture{kind, body})
			}
		}
	}
	python := os.Getenv("AISTUDIO_TEST_PYTHON")
	if python == "" {
		python = "python3"
	}
	cmd := exec.CommandContext(t.Context(), python, "-B", script)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "PYTHONPATH=" + filepath.Join(root, "src"), "HOME=" + cmd.Dir, "AISTUDIO_DATA_DIR=" + cmd.Dir, "AISTUDIO_CONFIG_FILE=" + filepath.Join(cmd.Dir, "offline.yaml")}
	b, _ := json.Marshal(cases)
	cmd.Stdin = bytes.NewReader(b)
	data, err := cmd.Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			t.Fatalf("Python oracle: %s", e.Stderr)
		}
		t.Fatal(err)
	}
	var py []any
	if err = json.Unmarshal(data, &py); err != nil || len(py) != len(cases) {
		t.Fatalf("invalid Python result: %v, %d cases", err, len(py))
	}
	for i, c := range cases {
		var got any
		switch c.Kind {
		case "frame":
			v := wire.ExtractOuterJSON(c.Body)
			if v == nil {
				v = []any{}
			}
			got = v
		case "eof":
			p := streaming.New(4096)
			_, err := p.Feed([]byte(c.Body))
			parts, e2 := p.Finish()
			texts := []string{}
			for _, p := range parts {
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			}
			got = texts
			if err != nil || e2 != nil {
				got = "rejected"
			}
		default:
			const model = "models/gemini-3.1-pro-preview"
			var turns []*wire.Content
			var req *GeminiRequest
			if c.Kind == "count" {
				req, err = ParseGeminiCountRequest(model, []byte(c.Body))
				if err == nil {
					turns, err = countContents(model, req)
				}
			} else {
				req, err = ParseGeminiRequest(model, []byte(c.Body))
				if err == nil {
					var w *wire.Request
					w, _, _, err = BuildWireRequest(req)
					if err == nil {
						if w.SystemInstruction != nil {
							turns = append(turns, w.SystemInstruction)
						}
						turns = append(turns, w.Contents...)
					}
				}
			}
			got = "rejected"
			if err == nil {
				texts := []string{}
				for _, r := range turns {
					for _, p := range r.Parts {
						if p.Text != nil && *p.Text != "" {
							texts = append(texts, *p.Text)
						}
					}
				}
				got = texts
			}
		}
		// Compare value semantics after removing language-specific number types.
		encoded, _ := json.Marshal(got)
		var normalized any
		if err := json.Unmarshal(encoded, &normalized); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(py[i], normalized) {
			t.Errorf("%s #%d: %s -> Python %v; Go %v", c.Kind, i, c.Body, py[i], normalized)
		}
	}
	t.Logf("Compared %d local Python/Go cases", len(cases))
}
