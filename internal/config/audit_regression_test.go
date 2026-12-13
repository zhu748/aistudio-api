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

func TestLoggingEditPreservesJSONAndRejectsSharedValues(t *testing.T) {
	withTempConfig(t, `{"logging":{"level":"ERROR"},"other":{"enabled":true}}`)
	level := "INFO"
	if _, err := UpdateLogging(&level, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if saved := Read(); !json.Valid([]byte(saved.Raw)) || saved.Document["other"].(map[string]any)["enabled"] != true {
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
