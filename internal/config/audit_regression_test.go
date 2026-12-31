package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNetworkEditPreservesYAMLCommentsAndReferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("AISTUDIO_CONFIG_FILE", path)
	t.Cleanup(Invalidate)
	const raw = "# deployment settings\ncommon: &options\n  request_limit: 14 # unrelated\ncopy: *options\nnetwork:\n  keepalive_interval: 60 # keep this\n  disconnect_grace_seconds: 30 # grace\n"
	if err := WriteYAML(raw); err != nil {
		t.Fatal(err)
	}
	initial := Read()
	updates := map[string]any{"disconnect_grace_seconds": 40, "keepalive_url": "https://fixture.invalid/health"}
	saved, err := EditNetwork(&initial.Revision, updates)
	if err != nil {
		t.Fatal(err)
	}
	if Read().Revision != saved.Revision || saved.Revision == initial.Revision {
		t.Fatal("the edited file and returned revision do not match")
	}
	for _, text := range []string{"# deployment settings", "&options", "*options", "request_limit: 14 # unrelated", "keepalive_interval: 60 # keep this", "disconnect_grace_seconds: 40 # grace"} {
		if !strings.Contains(saved.Raw, text) {
			t.Fatalf("network edit lost %q in %s", text, saved.Raw)
		}
	}
	if next, err := EditNetwork(&saved.Revision, updates); err != nil || next.Revision != saved.Revision || next.Raw != saved.Raw {
		t.Fatalf("same values produced a new revision: %+v %v", next, err)
	}
	if _, err := EditNetwork(&initial.Revision, updates); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("stale edit unexpectedly succeeded: %v", err)
	}
	for _, unsafe := range []string{
		"common: &net {disconnect_grace_seconds: 15}\nnetwork: *net\n",
		"common: &net {disconnect_grace_seconds: 15}\nnetwork: {<<: *net}\n",
		"network: &net {disconnect_grace_seconds: 15}\nother: *net\n",
	} {
		if err := WriteYAML(unsafe); err != nil {
			t.Fatal(err)
		}
		if _, err := EditNetwork(nil, updates); !errors.Is(err, ErrNetworkEditUnsupported) || Read().Raw != unsafe {
			t.Fatalf("shared network config was changed: %v %q", err, Read().Raw)
		}
	}
	if err := WriteYAML(`{"network":{"keepalive_interval":60}}`); err != nil {
		t.Fatal(err)
	}
	saved, err = EditNetwork(nil, updates)
	if err != nil || !json.Valid([]byte(saved.Raw)) {
		t.Fatalf("JSON config changed format: %q %v", saved.Raw, err)
	}
}

func TestEmbeddedDefaultsMatchesRepoDefaultsFile(t *testing.T) {
	repoDefaultsPath := filepath.Join("..", "..", "defaults", "config.yaml")
	diskBytes, err := os.ReadFile(repoDefaultsPath)
	if err != nil {
		t.Fatalf("read %s: %v", repoDefaultsPath, err)
	}
	embeddedBytes, err := os.ReadFile("defaults.yaml")
	if err != nil {
		t.Fatalf("read internal/config/defaults.yaml: %v", err)
	}
	if !bytes.Equal(diskBytes, embeddedBytes) {
		t.Fatalf("defaults/config.yaml and internal/config/defaults.yaml have drifted apart; keep them byte-identical")
	}
}

func TestReconnectEditAcceptsEmptyYAMLDocument(t *testing.T) {
	withTempConfig(t, "---\n# deployment note\n...\n")
	saved, err := EditReconnect(Read().ReconnectRevision(), 10)
	if err != nil || !strings.Contains(saved.Raw, "# deployment note") || !strings.Contains(saved.Raw, "disconnect_grace_seconds: 10") {
		t.Fatalf("edit empty YAML document: %q, %v", saved.Raw, err)
	}
}

func TestLoggingEditPreservesDocumentAndSkipsUnchangedWrites(t *testing.T) {
	t.Setenv("DEBUG", "")
	t.Setenv("AISTUDIO_DEBUG", "")
	t.Setenv("AISTUDIO_DUMP_FILE", "")
	t.Setenv("AISTUDIO_DUMP_TO_FILE", "")
	const raw = "# operator note\r\nother: &shared {enabled: true}\r\ncopy: *shared\r\nlogging:\r\n  level: INFO # preserve me\r\n"
	path := withTempConfig(t, raw)
	level, dump := "warn", false
	ls, err := UpdateLogging(&level, nil, &dump, nil, nil)
	if err != nil || ls.Level != "WARNING" || ls.DumpToFile {
		t.Fatalf("logging settings = %+v, err=%v", ls, err)
	}
	saved := Read()
	for _, want := range []string{"# operator note", "&shared", "copy: *shared", "level: WARNING # preserve me", "dump_to_file: false"} {
		if !strings.Contains(saved.Raw, want) {
			t.Fatalf("missing %q in %q", want, saved.Raw)
		}
	}
	if strings.Contains(strings.ReplaceAll(saved.Raw, "\r\n", ""), "\n") {
		t.Fatal("mixed line endings")
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateLogging(&level, nil, &dump, nil, nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || Read().Revision != saved.Revision {
		t.Fatalf("identical update unnecessarily rewrote configuration: %v", err)
	}
}

func TestEditCommentOnlyFilePreservesLineEndings(t *testing.T) {
	const raw = "# deployment settings\r\n# no final newline"
	withTempConfig(t, raw)
	saved, err := EditNetwork(nil, map[string]any{"disconnect_grace_seconds": 10})
	if err != nil || !strings.HasPrefix(saved.Raw, raw+"\r\nnetwork:") {
		t.Fatalf("structured edit mixed line endings: %q, %v", saved.Raw, err)
	}
}

func TestLoggingEditPreservesJSONAndRejectsSharedValues(t *testing.T) {
	const big = "184467440737095516171"
	withTempConfig(t, `{"logging":{"level":"ERROR","note":`+big+`},"other":{"enabled":true,"value":`+big+`}}`)
	level := "INFO"
	if _, err := UpdateLogging(&level, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if saved := Read(); !json.Valid([]byte(saved.Raw)) || strings.Count(saved.Raw, big) != 2 || saved.Document["other"].(map[string]any)["enabled"] != true {
		t.Fatalf("JSON document changed format or lost data: %q", saved.Raw)
	}
	for _, raw := range []string{
		"common: &shared {level: DEBUG}\nlogging: *shared\n",
		"common: &shared {level: DEBUG}\nlogging: {<<: *shared}\n",
		"logging: {level: &shared DEBUG}\ncopy: *shared\n",
	} {
		if err := WriteYAML(raw); err != nil {
			t.Fatal(err)
		}
		if _, err := UpdateLogging(&level, nil, nil, nil, nil); err == nil || Read().Raw != raw {
			t.Fatalf("shared YAML value edited: %q, err=%v", Read().Raw, err)
		}
	}
}

func TestReconnectReceiptTracksSnapshotAndRejectsUnreadableYAML(t *testing.T) {
	const initial = "network: {disconnect_grace_seconds: 19}\n"
	path := withTempConfig(t, initial)
	first := Read()
	before := first.ReconnectRevision()
	if len(before) != 64 {
		t.Fatal("missing initial field receipt")
	}
	for _, raw := range []string{
		initial + "---\nother: 1\n",
		"network: [\n",
		"network: {disconnect_grace_seconds: 19, disconnect_grace_seconds: 20}\n",
	} {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if bad := Read(); bad.Revision != first.Revision || bad.ReconnectRevision() != "" {
			t.Fatal("rejected YAML reused the last good receipt or lost runtime configuration")
		}
		if _, err := EditReconnect(before, 20); !errors.Is(err, ErrNetworkEditUnsupported) {
			t.Fatalf("edit of rejected configuration: %v", err)
		}
	}
	Invalidate()
	if Read().ReconnectRevision() != "" {
		t.Fatal("invalid initial file offered for editing")
	}
	if err := WriteYAML("# fresh config\n"); err != nil {
		t.Fatal(err)
	}
	missing := Read().ReconnectRevision()
	if len(missing) != 64 || missing == before {
		t.Fatal("missing field requires its own receipt")
	}
	saved, err := EditReconnect(missing, 20)
	if err != nil || saved.ReconnectRevision() != Read().ReconnectRevision() || saved.ReconnectRevision() == missing {
		t.Fatalf("saved receipt mismatch: %v", err)
	}
	if first.ReconnectRevision() != before {
		t.Fatal("reading a newer generation mutated an older snapshot")
	}
}

func BenchmarkReadReconnectRevision(b *testing.B) {
	b.Setenv("AISTUDIO_CONFIG_FILE", "defaults.yaml")
	Invalidate()
	b.Cleanup(Invalidate)
	want := Read().ReconnectRevision()
	if len(want) != 64 {
		b.Fatal("missing field receipt")
	}
	b.ReportAllocs()
	for b.Loop() {
		if Read().ReconnectRevision() != want {
			b.Fatal("field receipt changed")
		}
	}
}

func TestGenericEditPreservesUnchangedJSONNumbers(t *testing.T) {
	const big = "184467440737095516171"
	const raw = `{"display":{"enabled":false,"note":` + big + `,"values":[` + big + `,1]},"unrelated":{"number":` + big + `}}`
	withTempConfig(t, raw)
	before := Read()
	saved, err := Edit(&before.Revision, func(doc map[string]any) error {
		display := doc["display"].(map[string]any)
		display["enabled"] = true
		values := display["values"].([]any)
		values[1] = 2
		display["values"] = append(values, 3)
		return nil
	})
	if err != nil || !json.Valid([]byte(saved.Raw)) || strings.Count(saved.Raw, big) != 3 || !strings.Contains(saved.Raw, "["+big+",2,3]") || saved.Document["display"].(map[string]any)["enabled"] != true {
		t.Fatalf("unrelated JSON values were changed: %s, %v", saved.Raw, err)
	}
	if got := Read(); got.Raw != saved.Raw || got.Revision != saved.Revision {
		t.Fatalf("saved snapshot mismatch: %+v", got)
	}
}

func TestGenericEditPreservesNullAndEmptyContainers(t *testing.T) {
	withTempConfig(t, `{"items":[1],"options":{"mode":"demo"},"emptyItems":[2],"emptyOptions":{"key":3}}`)
	saved, err := Edit(nil, func(doc map[string]any) error {
		doc["items"] = []any(nil)
		doc["options"] = map[string]any(nil)
		doc["emptyItems"] = []any{}
		doc["emptyOptions"] = map[string]any{}
		return nil
	})
	const want = `{"emptyItems":[],"emptyOptions":{},"items":null,"options":null}`
	if err != nil || saved.Raw != want || Read().Raw != want {
		t.Fatalf("saved %s, want %s: %v", saved.Raw, want, err)
	}
}

func TestGenericNoOpKeepsFileAndRevision(t *testing.T) {
	for _, raw := range []string{
		"{\n  \"z\": 1,\n  \"display\": {\"enabled\":true}\n}\n",
		"# operator note\nz: 1.0\ndisplay: {enabled: true} # keep this\n",
	} {
		withTempConfig(t, raw)
		before := Read()
		saved, err := Edit(&before.Revision, func(doc map[string]any) error {
			doc["display"].(map[string]any)["enabled"] = true
			return nil
		})
		if err != nil || saved.Revision != before.Revision || saved.Raw != raw || Read().source != before.source {
			t.Errorf("no-op changed file or revision: %q, %v", saved.Raw, err)
		}
	}
}
