package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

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
