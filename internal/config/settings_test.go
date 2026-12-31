package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
)

func requireFileOp(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func withTempConfig(t *testing.T, yamlContent string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	requireFileOp(t, os.WriteFile(path, []byte(yamlContent), 0o600))
	t.Setenv("AISTUDIO_CONFIG_FILE", path)
	Invalidate()
	t.Cleanup(Invalidate)
	return path
}

func TestConfigRequiresOneYAMLDocumentAndKeepsLastGoodSnapshot(t *testing.T) {
	const old = "---\nsetting: original\n...\n# comment\n"
	const multiple = "setting: first\n---\nsetting: second\n"
	path := withTempConfig(t, old)
	before := Read()
	if before.Document["setting"] != "original" {
		t.Fatalf("single document was rejected: %+v", before)
	}
	disk := old
	for _, invalid := range []string{multiple, "null\n", "~\n", `!!null ""`, "[one, two]"} {
		if err := WriteYAML(invalid); err == nil {
			t.Fatalf("WriteYAML accepted %q", invalid)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != disk {
			t.Fatalf("rejected write modified config: %q, err=%v", raw, err)
		}
		requireFileOp(t, os.WriteFile(path, []byte(invalid), 0o600))
		disk = invalid
		if err := Update(func(map[string]any) error {
			t.Fatal("structured update attempted to rewrite invalid configuration")
			return nil
		}); err == nil {
			t.Fatal("structured update accepted invalid configuration")
		}
		if snapshot := Read(); snapshot.Document["setting"] != "original" || snapshot.Revision != before.Revision {
			t.Fatalf("discarded the last valid configuration after %q: %+v", invalid, snapshot)
		}
	}
	if err := WriteYAML("setting: repaired\n"); err != nil {
		t.Fatal(err)
	}
	if got := Read().Document["setting"]; got != "repaired" {
		t.Fatalf("snapshot did not recover after repair: %v", got)
	}
}

func TestLoadZeroValuesAndEnvFallbacks(t *testing.T) {
	withTempConfig(t, `
network:
  disconnect_grace_seconds: 0
logging:
  level: DEBUG
  upstream_snapshot_keep: 0
api_keys:
  - name: null
    key: sk-test-123
  - name: empty-key
    key: null
`)
	t.Setenv("AISTUDIO_PORT", "")
	t.Setenv("PORT", "9091")
	t.Setenv("AISTUDIO_ALLOW_NO_AUTH", "  TRUE ")
	t.Setenv("AISTUDIO_DISCONNECT_GRACE_SECONDS", "")
	t.Setenv("AISTUDIO_UPSTREAM_SNAPSHOT_KEEP", "")

	s := Load()
	if s.Port != 9091 {
		t.Fatalf("expected PORT fallback 9091, got %d", s.Port)
	}
	if !s.AllowNoAuth {
		t.Fatalf("expected trimmed/upper envBool true")
	}
	if s.DisconnectGraceSeconds != 0 {
		t.Fatalf("expected zero disconnect_grace_seconds preserved, got %d", s.DisconnectGraceSeconds)
	}
	ls := Logging()
	if ls.UpstreamSnapshotKeep != 0 {
		t.Fatalf("expected zero upstream_snapshot_keep preserved, got %d", ls.UpstreamSnapshotKeep)
	}

	t.Setenv("AISTUDIO_UPSTREAM_SNAPSHOT_KEEP", "42")
	if got := Logging().UpstreamSnapshotKeep; got != 42 {
		t.Fatalf("expected env AISTUDIO_UPSTREAM_SNAPSHOT_KEEP=42, got %d", got)
	}
	t.Setenv("AISTUDIO_DUMP_FILE", "dump")
	if !Logging().DumpToFile {
		t.Fatalf("expected AISTUDIO_DUMP_FILE=dump to enable DumpToFile")
	}
	t.Setenv("AISTUDIO_DUMP_FILE", "0")
	if Logging().DumpToFile {
		t.Fatalf("expected AISTUDIO_DUMP_FILE=0 to disable DumpToFile")
	}

	items := APIKeyItems()
	if len(items) != 1 || items[0].Key != "sk-test-123" || items[0].Name != "API Key" {
		t.Fatalf("unexpected APIKeyItems: %+v", items)
	}
}

func TestLoggingDirectoryEnvOverrideMatchesRuntime(t *testing.T) {
	withTempConfig(t, "logging:\n  dump_dir: from-config\n")
	for _, tc := range []struct{ env, wantEnv, wantEffective string }{
		{"   ", "", "from-config"}, {"  from-env ", "from-env", "from-env"},
	} {
		t.Setenv("AISTUDIO_DUMP_DIR", tc.env)
		if got := Load().DumpDir; got != tc.wantEnv {
			t.Errorf("runtime env directory = %q, want %q", got, tc.wantEnv)
		}
		if got := Logging().DumpDir; got != tc.wantEffective {
			t.Errorf("resolved directory = %q, want %q", got, tc.wantEffective)
		}
	}
}

func TestActiveWAAServerByIDAndURL(t *testing.T) {
	withTempConfig(t, `
waa:
  active_server: remote_spinsnow
  servers:
    - id: local_spidermonkey
      url: http://127.0.0.1:8081
    - id: remote_spinsnow
      url: https://waa.spinsnow.fun
`)
	t.Setenv("AISTUDIO_PROOF_SERVER_URL", "")
	t.Setenv("AISTUDIO_WAA_SERVER", "local_spidermonkey")
	srv := ActiveWAAServer()
	if srv.ID != "local_spidermonkey" || srv.URL != "http://127.0.0.1:8081" {
		t.Fatalf("expected lookup by ID, got %+v", srv)
	}

	t.Setenv("AISTUDIO_WAA_SERVER", "https://custom.example.com")
	srv = ActiveWAAServer()
	if srv.URL != "https://custom.example.com" {
		t.Fatalf("expected lookup by URL, got %+v", srv)
	}

	t.Setenv("AISTUDIO_WAA_SERVER", "")
	t.Setenv("AISTUDIO_PROOF_SERVER_URL", "https://proof.example.com")
	srv = ActiveWAAServer()
	if srv.URL != "https://proof.example.com" {
		t.Fatalf("expected AISTUDIO_PROOF_SERVER_URL override, got %+v", srv)
	}
}

func TestConcurrentUpdateAndGet(t *testing.T) {
	withTempConfig(t, "network:\n  disconnect_grace_seconds: 15\n")
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			if err := Update(func(doc map[string]any) error {
				doc["network"].(map[string]any)["disconnect_grace_seconds"] = i
				return nil
			}); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			for range 20 {
				if _, ok := Get()["network"].(map[string]any)["disconnect_grace_seconds"]; !ok {
					t.Error("reader observed incomplete network configuration")
				}
			}
		})
	}
	wg.Wait()
}

func TestSnapshotAndEditUseTheCurrentFileGeneration(t *testing.T) {
	path := withTempConfig(t, "setting: 1.0\n")
	original := Read()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := path + ".new"
	requireFileOp(t, os.WriteFile(replacement, []byte("setting: 2.0\n"), 0o600))
	requireFileOp(t, os.Chtimes(replacement, info.ModTime(), info.ModTime()))
	requireFileOp(t, os.Rename(replacement, path))
	current := Read()
	if current.Document["setting"] != 2.0 || current.Revision == original.Revision {
		t.Fatalf("snapshot missed a same-size replacement: %+v", current)
	}
	_, err = Edit(&original.Revision, func(map[string]any) error {
		t.Fatal("edit used an outdated revision")
		return nil
	})
	if !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("edit conflict = %v", err)
	}
	saved, err := Edit(&current.Revision, func(doc map[string]any) error {
		doc["setting"] = 2 // Same number, different YAML type.
		return nil
	})
	if err != nil || saved.Document["setting"] != 2 || Read().Document["setting"] != 2 || saved.Revision != Revision() {
		t.Fatalf("edit receipt = %+v, %v", saved, err)
	}
}

func TestDumpAliasDoesNotOverrideOrdinaryBooleans(t *testing.T) {
	const name = "AISTUDIO_TEST_BOOL"
	t.Setenv(name, " Dump ")
	if envBool(false, name) || !envBool(true, name) || !envDumpBool(false, name) {
		t.Fatal("dump should enable logging, but leave ordinary defaults unchanged")
	}
}

func TestPreparedYAMLWritesOnlyValidatedTextAgainstCurrentFile(t *testing.T) {
	path := withTempConfig(t, "setting: old\n")
	base := Read().Revision
	if _, save, err := PrepareYAML("setting: ["); err == nil || save != nil {
		t.Fatal("invalid YAML produced a save function")
	}
	const raw = "# preserved\r\nsetting: 'next'\r\n"
	doc, save, err := PrepareYAML(raw)
	if err != nil || doc["setting"] != "next" {
		t.Fatalf("prepare: %v, %v", doc, err)
	}
	doc["setting"] = "not the submitted text"
	const newer = "setting: external\n"
	requireFileOp(t, os.WriteFile(path, []byte(newer), 0o600))
	if _, err := save(&base); !errors.Is(err, ErrConfigConflict) || Read().Raw != newer {
		t.Fatalf("stale save did not preserve the external edit: %v", err)
	}
	current := Read().Revision
	revision, err := save(&current)
	if err != nil || revision != yamlRevision([]byte(raw)) || Read().Raw != raw {
		t.Fatalf("saved text or receipt mismatch: %v", err)
	}
}

func TestWriteYAMLThroughLinkedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Win32 cleans .. before following directory links")
	}
	t.Chdir(t.TempDir())
	if err := os.Symlink(t.TempDir(), "link"); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", "link/../nested/config.yaml")
	t.Cleanup(Invalidate)
	const raw = "setting: linked\n"
	if err := WriteYAML(raw); err != nil || Read().Raw != raw {
		t.Errorf("save through linked parent: %v", err)
	}
	if _, err := os.Stat("nested"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created directory under the lexical parent: %v", err)
	}
}

func TestWriteYAMLFileBindMountFallback(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EBUSY, syscall.EXDEV, syscall.EPERM, syscall.EACCES} {
		t.Run(errno.Error(), func(t *testing.T) {
			path := withTempConfig(t, "setting: old\n")
			requireFileOp(t, os.Chmod(path, 0o644))
			const next = "setting: fallback-ok\n"
			if err := writeYAMLFile(path, []byte(next), func(string, string) error { return errno }); err != nil {
				t.Fatalf("writeYAMLFile fallback failed for %v: %v", errno, err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Errorf("fallback mode %o; want 600", info.Mode().Perm())
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != next {
				t.Fatalf("content = %q, err = %v; want %q", got, err, next)
			}
		})
	}
	t.Run("enospc-fails", func(t *testing.T) {
		path := withTempConfig(t, "setting: keep\n")
		err := writeYAMLFile(path, []byte("setting: broken\n"), func(string, string) error { return syscall.ENOSPC })
		if !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("err = %v, want ENOSPC", err)
		}
		got, rerr := os.ReadFile(path)
		if rerr != nil || string(got) != "setting: keep\n" {
			t.Fatalf("existing file altered: %q, err=%v", got, rerr)
		}
	})
}

func TestKeepaliveURLWithAtSignOutsideAuthority(t *testing.T) {
	for _, raw := range []string{"https://example.com?to=a@b", "https://example.com#@target"} {
		if _, ok := ValidateKeepaliveURL(raw, false); !ok {
			t.Errorf("rejected URL without userinfo: %q", raw)
		}
	}
	for _, raw := range []string{"https://@example.com?to=a@b", "https://user@example.com/?ok=yes"} {
		if _, ok := ValidateKeepaliveURL(raw, false); ok {
			t.Errorf("accepted URL with userinfo: %q", raw)
		}
	}
}

func TestFractionalYAMLIntervalsAndRetentionUseIntegerDefaults(t *testing.T) {
	withTempConfig(t, `
network:
  keepalive_interval: 7.9
  disconnect_grace_seconds: 3.9
cookie_keepalive:
  interval_minutes: 1.9
logging:
  upstream_snapshot_keep: 0.9
enhancements:
  cache_replay:
    ttl_seconds: 35.9
    max_entries: 3.9
`)
	for _, key := range []string{"AISTUDIO_KEEPALIVE_INTERVAL", "AISTUDIO_DISCONNECT_GRACE_SECONDS", "AISTUDIO_COOKIE_KEEPALIVE_INTERVAL_MINUTES", "AISTUDIO_UPSTREAM_SNAPSHOT_KEEP"} {
		t.Setenv(key, "")
	}
	snap := Read()
	network := snap.Document["network"].(map[string]any)
	if got := KeepaliveFromYAML(network).Interval; got != 60 {
		t.Errorf("fractional keepalive interval truncated to %d; want default 60", got)
	}
	if got, source := DisconnectGrace(network); got != 0 || source != "invalid" {
		t.Errorf("invalid reconnect window: %d, %s", got, source)
	}
	if got := snap.CookieKeepalive().IntervalMinutes; got != 15 {
		t.Errorf("fractional cookie keepalive interval truncated to %d; want default 15", got)
	}
	if got := snap.Logging().UpstreamSnapshotKeep; got != 10 {
		t.Errorf("fractional snapshot retention truncated to %d; want default 10", got)
	}
	if got := CacheReplayConfigFrom(snap); got != DefaultCacheReplaySettings() {
		t.Errorf("fractional replay settings: %+v", got)
	}
}

func TestBindMountFallbackPublishesOnlyCompleteGenerations(t *testing.T) {
	const old, next = "setting: old\n", "setting: new-value\n"
	path := withTempConfig(t, old)
	if Read().Document["setting"] != "old" {
		t.Fatal("initial configuration not loaded")
	}
	ctx := t.Context()
	var readers sync.WaitGroup
	t.Cleanup(readers.Wait)
	for range 4 {
		readers.Go(func() {
			for ctx.Err() == nil {
				snap := Read()
				if snap.Raw != old && snap.Raw != next {
					t.Errorf("runtime published a partially written generation: %q", snap.Raw)
					return
				}
			}
		})
	}
	for i := range 128 {
		raw := old
		if i%2 == 0 {
			raw = next
		}
		if err := writeYAMLFile(path, []byte(raw), func(string, string) error { return syscall.EBUSY }); err != nil {
			t.Fatal(err)
		}
	}
}
