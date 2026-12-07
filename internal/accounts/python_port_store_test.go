package accounts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPythonPortQuarantineSurvivesRestartAndMigration(t *testing.T) {
	for _, name := range []string{"registry", "presets"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, name+".json")
			const broken = "{bad data"
			if err := os.WriteFile(file, []byte(broken), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewStore(dir); err == nil {
				t.Fatal("corrupt store was silently accepted")
			}
			if _, err := NewStore(dir); err == nil {
				t.Fatal("restart mistook quarantine for a new empty store")
			}
			backups, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			protected := false
			for _, entry := range backups {
				if !strings.Contains(entry.Name(), "corrupt") {
					continue
				}
				b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
				if err == nil && string(b) == broken {
					protected = true
				}
			}
			if !protected {
				t.Fatal("original bytes not preserved in quarantine")
			}
			valid := "{}"
			if name == "registry" {
				valid = `{"accounts":{}}`
			}
			if err := os.WriteFile(file, []byte(valid), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewStore(dir); err != nil {
				t.Fatalf("restored store refused: %v", err)
			}
		})
	}
	for _, marker := range []string{"registry.corrupt.20261206.json", ".corrupt.20261206.presets.json"} {
		t.Run(marker, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, marker), []byte("old quarantine"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewStore(dir); err == nil {
				t.Fatal("Python quarantine not detected when migrating")
			}
		})
	}
}
