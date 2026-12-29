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
			// A failed repair must not replace an earlier backup.
			broken := []string{"{bad data", "", " \t\r\n", "null"}
			for _, original := range broken {
				if err := os.WriteFile(file, []byte(original), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := NewStore(dir); err == nil {
					t.Fatal("corrupt store was silently accepted")
				}
				if _, err := NewStore(dir); err == nil {
					t.Fatal("restart mistook quarantine for a new empty store")
				}
			}
			backups, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			protected := make(map[string]bool)
			for _, entry := range backups {
				if !strings.Contains(entry.Name(), "corrupt") {
					continue
				}
				b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
				if err != nil {
					t.Fatal(err)
				}
				protected[string(b)] = true
			}
			for _, original := range broken {
				if !protected[original] {
					t.Fatalf("original %q not preserved in quarantine", original)
				}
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

func TestRegistryRejectsConflictingAccountIdentities(t *testing.T) {
	for _, raw := range []string{
		`{"accounts":{"one":{"id":"two"},"two":{"id":"two"}}}`,
		`{"accounts":{"one":{"id":"two"}}}`,
		`{"accounts":{"bad/slot":{"id":"two"}}}`,
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "registry.json")
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewStore(dir); err == nil {
			t.Fatalf("accepted ambiguous registry %s", raw)
		}
		if _, err := NewStore(dir); err == nil {
			t.Fatal("ambiguous registry replaced by an empty store")
		}
		files, err := filepath.Glob(filepath.Join(dir, ".registry.corrupt.*.json"))
		if err != nil || len(files) != 1 {
			t.Fatalf("quarantined registry missing: %v, %v", files, err)
		}
		if got, err := os.ReadFile(files[0]); err != nil || string(got) != raw {
			t.Fatalf("registry was not preserved: %s, %v", got, err)
		}
	}
}

func TestReservedAccountStorePaths(t *testing.T) {
	for _, id := range []string{"registry.json", "presets.json", "REGISTRY.JSON"} {
		dir := t.TempDir()
		s, err := NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if IsValidAccountID(id) || s.Create(Meta{ID: id}, nil) == nil {
			t.Errorf("reserved store file accepted as an account directory: %q", id)
		}
		if _, err := NewStore(dir); err != nil {
			t.Fatalf("reserved account corrupted store: %v", err)
		}
	}
}
