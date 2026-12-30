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
	dir := withCLIConfig(t, "api_keys: []\n")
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
	open := &config.Settings{AllowNoAuth: true}
	if err := configureAuthWithConsole(open, io.Discard); err != nil || open.WebPassword != "" {
		t.Fatal("explicit open mode must not generate a bootstrap password")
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

func TestStartupPreservesCustomPresetWithTemplateID(t *testing.T) {
	dir := withCLIConfig(t, "account_presets:\n  - id: shared\n    name: Template\n")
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
