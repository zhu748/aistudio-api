package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/logging"
)

func TestBootstrapSecretNotRetainedByManagementLogs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("api_keys: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", path)
	config.Invalidate()
	t.Cleanup(config.Invalidate)
	if err := logging.StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logging.StopArchive)
	s := &config.Settings{}
	var boot bytes.Buffer
	if err := configureAuthWithConsole(s, &boot); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(boot.String(), s.WebPassword) {
		t.Fatal("operator console did not receive bootstrap password")
	}
	failed := &config.Settings{}
	if err := configureAuthWithConsole(failed, unavailableConsole{}); err == nil || failed.WebPassword != "" {
		t.Fatal("expected startup error when generated password cannot be delivered to operator")
	}
	if len(s.WebPassword) < 12 {
		t.Fatal("bootstrap did not configure a password")
	}
	es, _ := logging.RecentSnapshot("ALL", 100, "", "desc", "", "", "", "")
	for _, e := range es {
		if strings.Contains(e.Message, s.WebPassword) {
			t.Error("bootstrap secret retained in log ring")
			break
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), s.WebPassword) {
			t.Error("bootstrap secret retained in log archive")
		}
	}
}

type unavailableConsole struct{}

func (unavailableConsole) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestParseConfiguredPortDiffersFromEphemeral(t *testing.T) {
	unset, err := parseServerArgs([]string{"server"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ephemeral, err := parseServerArgs([]string{"server", "--port", "0"}, io.Discard)
	if err != nil || ephemeral != 0 || unset == ephemeral {
		t.Errorf("configured and ephemeral ports are indistinguishable: %d / %d (%v)", unset, ephemeral, err)
	}
	if _, err := parseServerArgs([]string{"server", "server"}, io.Discard); err == nil {
		t.Error("accepted duplicate subcommand")
	}
}

func TestStartupPreservesCustomPresetWithTemplateID(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cfg.yaml")
	if err := os.WriteFile(p, []byte("account_presets:\n  - id: shared\n    name: Template\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", p)
	config.Invalidate()
	t.Cleanup(config.Invalidate)
	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SavePreset(accounts.Preset{ID: "shared", Name: "My label", Action: "snapshot"}); err != nil {
		t.Fatal(err)
	}
	loadConfigPresets(store)
	out, ok := store.GetPreset("shared")
	if !ok || out.IsSystem || out.Name != "My label" {
		t.Fatalf("startup overwrote user metadata: %#v", out)
	}
}
