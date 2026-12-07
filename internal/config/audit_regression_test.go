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
