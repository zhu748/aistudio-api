//go:build amd64 || arm64

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"aistudioapi/internal/nativeupdate"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	return b
}

func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected leftover: %s (%v)", path, err)
	}
}

type fixtureRelease struct {
	release
	binary    []byte
	ociDigest string
	routes    map[string][]byte // immutable OCI fixture, shared by independent subtests
}

func newFixtureRelease(r release, binary []byte) fixtureRelease {
	routes := map[string][]byte{anonymous: []byte(`{"token":"public-read"}`)}
	layers := []layer{}
	for _, obj := range []struct {
		name, media string
		data        []byte
	}{{asset, "application/octet-stream", binary}, {asset + ".json", "application/json", r.raw}, {asset + ".bundle.json", bundleMedia, r.sig}} {
		d := "sha256:" + digest(obj.data)
		layers = append(layers, layer{obj.media, d, int64(len(obj.data)), map[string]string{"org.opencontainers.image.title": obj.name}})
		routes[registry+"blobs/"+d] = obj.data
	}
	index, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": manifestMedia, "artifactType": nativeMedia, "layers": layers})
	ociDigest := digest(index)
	routes[registry+"manifests/sha256:"+ociDigest] = index
	routes[registry+fmt.Sprintf("manifests/native-%s-%d-%d-%s", r.Commit, r.RunID, r.Attempt, runtime.GOARCH)] = index
	return fixtureRelease{r, binary, ociDigest, routes}
}

func (f fixtureRelease) prepare() nativeupdate.Request {
	return nativeupdate.Request{Action: "prepare", Tag: f.Tag, Commit: f.Commit, RunID: f.RunID, Attempt: f.Attempt, Digest: f.ociDigest}
}

func (f fixtureRelease) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.github.com" {
		if req.Header.Get("Authorization") != "" || req.Method != "GET" || req.URL.Scheme != "https" {
			return nil, fmt.Errorf("unexpected API credentials")
		}
		repo := map[string]any{"full_name": nativeupdate.Repo, "id": nativeupdate.RepoID, "owner": map[string]any{"id": nativeupdate.OwnerID}}
		var value any
		switch strings.TrimPrefix(req.URL.Path, "/repos/"+nativeupdate.Repo) {
		case "/branches/main":
			value = map[string]any{"name": "main", "commit": map[string]string{"sha": f.Commit}}
		case "/actions/workflows/native-gateway.yml/runs":
			if req.URL.Query().Get("head_sha") != f.Commit {
				return nil, fmt.Errorf("wrong commit")
			}
			value = map[string]any{"workflow_runs": []any{map[string]any{
				"id": f.RunID, "run_number": serial(f.Tag), "run_attempt": f.Attempt, "head_branch": "main", "head_sha": f.Commit, "event": "push", "status": "completed", "conclusion": "success", "path": nativeupdate.Workflow, "repository": repo, "head_repository": repo,
			}}}
		case fmt.Sprintf("/actions/runs/%d/attempts/%d/jobs", f.RunID, f.Attempt):
			var jobs []any
			for _, name := range []string{"Build and test native gateways", "Publish native amd64", "Publish native arm64"} {
				jobs = append(jobs, map[string]any{"run_id": f.RunID, "run_attempt": f.Attempt, "name": name, "status": "completed", "conclusion": "success", "head_sha": f.Commit})
			}
			value = map[string]any{"jobs": jobs}
		default:
			return nil, fmt.Errorf("unexpected path")
		}
		data, _ := json.Marshal(value)
		return &http.Response{StatusCode: 200, ContentLength: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header)}, nil
	}
	address := req.URL.String()
	data, ok := f.routes[address]
	want := "Bearer public-read"
	if address == anonymous {
		want = ""
	}
	if !ok || req.Method != "GET" || req.Header.Get("Authorization") != want || req.Header.Get("Cookie") != "" {
		return nil, fmt.Errorf("unexpected request")
	}
	return &http.Response{StatusCode: 200, ContentLength: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header)}, nil
}

func testReleases(t *testing.T) (ed25519.PrivateKey, fixtureRelease, fixtureRelease) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	root := t.TempDir()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git required to produce test build metadata")
	}
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = root
		for _, v := range os.Environ() {
			if !strings.HasPrefix(v, "GIT_") {
				cmd.Env = append(cmd.Env, v)
			}
		}
		cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", name, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	run("git", "init", "-q")
	for path, data := range map[string][]byte{
		"go.mod":                        []byte("module aistudioapi\n\ngo 1.27\n"),
		"cmd/aistudio-api/main.go":      read(t, "testdata/main.go"),
		"internal/nativeupdate/link.go": read(t, "../../internal/nativeupdate/link.go"),
	} {
		dest := filepath.Join(root, path)
		must(t, os.MkdirAll(filepath.Dir(dest), 0700))
		must(t, durable(dest, data))
	}
	run("git", "add", ".")
	build := func(tag string) fixtureRelease {
		t.Helper()
		run("git", "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", tag)
		sha := run("git", "rev-parse", "HEAD")
		path := filepath.Join(t.TempDir(), asset)
		run("go", "build", "-trimpath", "-tags", "aistudio_native", "-ldflags=-s -w", "-o", path, "./cmd/aistudio-api")
		b := read(t, path)
		h := sha256.Sum256(b)
		m := manifest{serial(tag) + 100, 1, 2, 1, nativeupdate.Repo, tag, runtime.GOOS, runtime.GOARCH, sha, hex.EncodeToString(h[:]), int64(len(b))}
		raw, err := json.Marshal(m)
		must(t, err)
		return newFixtureRelease(release{m, raw, ed25519.Sign(priv, raw)}, b)
	}
	return priv, build("build-1"), build("build-2")
}

func installFixture(t *testing.T, priv ed25519.PrivateKey, old, next fixtureRelease) *launcher {
	t.Helper()
	base := t.TempDir()
	must(t, os.Chmod(base, 0700))
	must(t, os.Mkdir(filepath.Join(base, "runtime"), 0700))
	must(t, durable(filepath.Join(base, "runtime", "accounts.db"), []byte("preserve")))
	l := &launcher{base: base, client: &http.Client{Transport: old}, verifier: func(m manifest, raw, bundle []byte) error {
		if !ed25519.Verify(priv.Public().(ed25519.PublicKey), raw, bundle) {
			return errRelease
		}
		return nil
	}}
	must(t, l.installCurrent(t.Context(), func(context.Context) ([]byte, error) { return []byte(`{"mediaType":"test-only"}`), nil }))
	l.client.Transport = next
	if l.load(true) == nil {
		t.Fatal("reinstalled over existing state")
	}
	must(t, l.load(false))
	l.current = old.release
	return l
}

func TestSignedNativeLifecycle(t *testing.T) {
	priv, old, next := testReleases(t)
	t.Run("first-install-journal-failure-allows-retry", func(t *testing.T) {
		t.Parallel()
		l := &launcher{base: t.TempDir(), client: &http.Client{Transport: old}}
		tempState := filepath.Join(l.base, ".state.tmp")
		injectFailure := true
		l.verifier = func(m manifest, raw, bundle []byte) error {
			if !ed25519.Verify(priv.Public().(ed25519.PublicKey), raw, bundle) {
				return errRelease
			}
			// The seed exists only during the final local verification.
			if _, err := os.Stat(filepath.Join(l.base, "seed")); injectFailure && err == nil {
				must(t, os.Mkdir(tempState, 0700))
			}
			return nil
		}
		trust := func(context.Context) ([]byte, error) { return []byte(`{"mediaType":"test-only"}`), nil }
		if err := l.installCurrent(t.Context(), trust); err == nil {
			t.Fatal("installed despite an unwritable journal")
		}
		absent(t, filepath.Join(l.base, old.Tag))
		absent(t, filepath.Join(l.base, "state.json"))
		absent(t, filepath.Join(l.base, rootName))
		must(t, os.Remove(tempState))
		injectFailure = false
		must(t, l.installCurrent(t.Context(), trust))
	})
	t.Run("reject-wrong-signature-platform-version", func(t *testing.T) {
		t.Parallel()
		l := installFixture(t, priv, old, next)
		if _, err := l.signed(next.raw, old.sig); err == nil {
			t.Fatal("accepted wrong signature")
		}
		for _, change := range []func(*manifest){
			func(m *manifest) { m.OS = "windows" },
			func(m *manifest) { m.Arch = "unknown" },
			func(m *manifest) { m.DataSchema = 2 },
			func(m *manifest) { m.Tag = "../v3" },
			func(m *manifest) { m.Repo = "elsewhere" },
			func(m *manifest) { m.Commit = "short" },
			func(m *manifest) { m.Size = maxBinary + 1 },
		} {
			m := next.manifest
			change(&m)
			raw, err := json.Marshal(m)
			must(t, err)
			if _, err := l.signed(raw, ed25519.Sign(priv, raw)); err == nil {
				t.Fatal("accepted unsupported manifest")
			}
		}
		for _, tag := range []string{"build-0", "build-1", "build-01", "latest", "../../anything"} {
			if _, err := l.candidate(t.Context(), nativeupdate.Request{Action: "check", Tag: tag, Commit: next.Commit, RunID: next.RunID, Attempt: next.Attempt}); err == nil {
				t.Fatal("allowed rollback")
			}
		}
		if err := l.stage(next.release, func(w io.Writer) error { _, err := w.Write(old.binary); return err }); err == nil {
			t.Fatal("accepted wrong digest")
		}
		must(t, l.discard(false))
		absent(t, filepath.Join(l.base, ".stage-build-2"))
		m := old.manifest
		m.Commit = next.Commit
		path := filepath.Join(l.base, old.Tag, asset)
		if verifyExecutable(path, m) == nil {
			t.Fatal("accepted mismatched VCS metadata")
		}
		lock, err := acquire(l.base)
		must(t, err)
		defer lock.Close()
		if _, err := acquire(l.base); err == nil {
			t.Fatal("two supervisors")
		}
		if _, err := acquire(filepath.Join(l.base, "runtime", "..") + "/."); err == nil {
			t.Fatal("noncanonical path")
		}
		external := filepath.Join(t.TempDir(), "external")
		must(t, os.Symlink(path, external))
		if verifyExecutable(external, old.manifest) == nil {
			t.Fatal("followed symlink")
		}
		must(t, os.Remove(external))
		must(t, os.Link(path, external))
		if verifyExecutable(path, old.manifest) == nil {
			t.Fatal("accepted hardlink")
		}
	})
	t.Run("old-key-installation-and-stale-reference", func(t *testing.T) {
		t.Parallel()
		l := installFixture(t, priv, old, next)
		for _, change := range []func(*nativeupdate.Request){
			func(q *nativeupdate.Request) { q.Digest = strings.Repeat("a", 64) },
			func(q *nativeupdate.Request) { q.Attempt++ },
			func(q *nativeupdate.Request) { q.RunID++ },
			func(q *nativeupdate.Request) { q.Commit = old.Commit },
			func(q *nativeupdate.Request) { q.Tag = "build-3" },
		} {
			q := next.prepare()
			change(&q)
			if _, err := l.candidate(t.Context(), q); err == nil {
				t.Fatal("candidate changed after confirmation")
			}
		}
		must(t, durable(filepath.Join(l.base, "release-key.pem"), []byte("legacy")))
		if l.load(false) == nil || l.install(t.Context()) == nil {
			t.Fatal("silently changed legacy trust model")
		}
		if !l.matches(old.release) {
			t.Fatal("modified legacy installation")
		}
	})
	t.Run("activation-journal-unwritable", func(t *testing.T) {
		t.Parallel()
		l := installFixture(t, priv, old, next)
		conn, peer := net.Pipe()
		defer peer.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		p := &process{conn: conn, dec: json.NewDecoder(conn), enc: json.NewEncoder(conn)}
		done := make(chan string, 1)
		go func() {
			defer conn.Close()
			done <- l.handle(ctx, p)
		}()
		enc, dec := json.NewEncoder(peer), json.NewDecoder(peer)
		call := func(q nativeupdate.Request) nativeupdate.Reply {
			t.Helper()
			must(t, enc.Encode(q))
			var reply nativeupdate.Reply
			must(t, dec.Decode(&reply))
			return reply
		}
		q := next.prepare()
		if r := call(q); r.Tag != next.Tag || r.Error != "" {
			t.Fatal("prepare failed")
		}
		// Refuse the atomic journal write, including the cleanup marker.
		must(t, durable(filepath.Join(l.base, ".state.tmp"), []byte("busy")))
		q.Action = "activate"
		if r := call(q); r.Error != nativeupdate.Storage.Error() || r.Commit != old.Commit || !r.CleanupPending {
			t.Fatal("failed journal write not reported")
		}
		if r := call(nativeupdate.Request{Action: "status"}); r.Commit != old.Commit || !r.CleanupPending || r.Error != "" {
			t.Fatal("prior gateway lost launcher status or cleanup warning")
		}
		must(t, peer.Close())
		if target := <-done; target != "" || l.state.Switching || !l.matches(old.release) {
			t.Fatal("switched despite journal failure")
		}
		must(t, l.load(false))
		absent(t, filepath.Join(l.base, next.Tag))
		if l.state.Active != old.Tag || l.state.Cleanup != nil {
			t.Fatal("could not recover the previous installation on restart")
		}
	})
	t.Run("lost-private-ack", func(t *testing.T) {
		t.Parallel()
		l := installFixture(t, priv, old, next)
		// The old gateway times out while the launcher is saving its journal.
		// A closed peer cannot accept the activation reply.
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		p := &process{conn: conn, dec: json.NewDecoder(conn), enc: json.NewEncoder(conn)}
		done := make(chan string, 1)
		go func() { done <- l.handle(ctx, p) }()
		q := next.prepare()
		must(t, json.NewEncoder(peer).Encode(q))
		var reply nativeupdate.Reply
		must(t, json.NewDecoder(peer).Decode(&reply))
		if reply.Tag != next.Tag || reply.Error != "" {
			t.Fatal("prepare failed")
		}
		q.Action = "activate"
		must(t, json.NewEncoder(peer).Encode(q))
		must(t, peer.Close())
		if target := <-done; target != "" || !l.state.Switching {
			t.Fatalf("lost activation reply must not stop the gateway: target %q, switching %t", target, l.state.Switching)
		}
		must(t, l.discard(true))
		absent(t, filepath.Join(l.base, next.Tag))
		if !l.matches(old.release) {
			t.Fatal("prior version no longer available")
		}
	})
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("launch-failure=%t", fail), func(t *testing.T) {
			// The parent schedules our two subtests before either starts the
			// child. Reserve distinct ports until each fixture is ready.
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			t.Parallel()
			l := installFixture(t, priv, old, next)
			lock, err := acquire(l.base)
			must(t, err)
			defer lock.Close()
			l.lock = lock
			l.port = fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
			must(t, listener.Close())
			runtimeDir := filepath.Join(l.base, "runtime")
			must(t, durable(filepath.Join(runtimeDir, "request"), []byte(next.Commit)))
			want, result, removed := next.Commit+" updated", next.Tag, old.Tag
			if fail {
				must(t, durable(filepath.Join(runtimeDir, "unhealthy"), []byte(next.Commit)))
				want, result, removed = old.Commit+" rolled_back", old.Tag, next.Tag
			}
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				done <- l.serve(ctx)
			}()
			for {
				select {
				case err := <-done:
					t.Fatalf("launcher exited unexpectedly: %v", err)
				case <-ctx.Done():
					t.Fatal("no restart acknowledgement")
				case <-time.After(50 * time.Millisecond):
				}
				if b, _ := os.ReadFile(filepath.Join(runtimeDir, "result")); len(b) > 0 {
					if string(b) != want {
						t.Fatalf("result %q, expected %q", b, want)
					}
					break
				}
			}
			cancel()
			must(t, <-done)
			must(t, l.load(false))
			if l.state.Active != result || l.state.High != 2 || l.state.Candidate != nil || l.state.Cleanup != nil {
				t.Fatalf("wrong outcome: %+v", l.state)
			}
			absent(t, filepath.Join(l.base, removed))
			absent(t, filepath.Join(l.base, ".stage-build-2"))
			if string(read(t, filepath.Join(runtimeDir, "accounts.db"))) != "preserve" {
				t.Fatal("data changed")
			}
		})
	}
	for _, phase := range []string{"prepared", "probation", "committed", "partial-cleanup", "cleanup-warning"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			l := installFixture(t, priv, old, next)
			_, err := l.prepare(t.Context(), next.prepare())
			must(t, err)
			if _, err := l.candidate(t.Context(), next.prepare()); err == nil {
				t.Fatal("second update during preparation")
			}
			s := l.state
			want, removed := old.Tag, next.Tag
			switch phase {
			case "prepared":
			case "probation":
				s.Switching, s.High = true, 2
			default:
				s.Active, s.High, s.Outcome, s.Candidate, s.Cleanup = next.Tag, 2, "updated", nil, old.receipt()
				want, removed = next.Tag, old.Tag
			}
			must(t, l.save(s))
			must(t, durable(filepath.Join(l.base, ".state.tmp"), []byte("interrupted")))
			if phase == "partial-cleanup" {
				must(t, os.Remove(filepath.Join(l.base, old.Tag, asset)))
			}
			sentinel := filepath.Join(l.base, old.Tag, "not-a-release-file")
			if phase == "cleanup-warning" {
				must(t, durable(sentinel, []byte("preserve")))
			}
			l = &launcher{base: l.base, verifier: l.verifier}
			must(t, l.load(false))
			if phase == "committed" && !l.matches(old.release) {
				t.Fatal("retired old version before restart admission")
			}
			l.retryCleanup() // successful restart admission
			if phase == "cleanup-warning" {
				if l.state.Active != next.Tag || l.state.Cleanup == nil || string(read(t, sentinel)) != "preserve" {
					t.Fatal("rolled back or touched unrelated data")
				}
				must(t, os.Remove(sentinel))
				must(t, l.load(false))
				l.retryCleanup()
			}
			if l.state.Cleanup != nil || l.state.Active != want || l.state.Candidate != nil || l.state.Switching {
				t.Fatalf("recovery: %+v", l.state)
			}
			absent(t, filepath.Join(l.base, removed))
			absent(t, filepath.Join(l.base, ".state.tmp"))
		})
	}
}

func TestAssetRedirectAllowlist(t *testing.T) {
	client := releaseClient()
	for _, host := range []string{"github.com", "pkg-containers.githubusercontent.com", "release-assets.githubusercontent.com.evil.invalid", "elsewhere.invalid"} {
		req := &http.Request{URL: &url.URL{Scheme: "https", Host: host}, Header: make(http.Header)}
		req.Header.Set("Referer", "sensitive")
		req.Header.Set("Authorization", "must-not-redirect")
		err := client.CheckRedirect(req, []*http.Request{{URL: &url.URL{Scheme: "https", Host: "ghcr.io", Path: "/v2/" + nativeupdate.Repo + "/blobs/sha256:test"}}})
		if (err == nil) != (host == "pkg-containers.githubusercontent.com") || (err == nil && (req.Referer() != "" || req.Header.Get("Authorization") != "")) {
			t.Fatalf("bad redirect policy %q", host)
		}
	}
}

// Run the failing file write in a subprocess: RLIMIT_FSIZE is process-wide.
func TestDurableFileFailureAllowsRetry(t *testing.T) {
	if path := os.Getenv("LAUNCHER_FSIZE_TEST_FILE"); path != "" {
		signal.Ignore(syscall.SIGXFSZ)
		must(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1, Max: 1}))
		if durable(path, []byte("partial")) == nil {
			t.Fatal("expected write failure")
		}
		absent(t, path)
		return
	}

	path := filepath.Join(t.TempDir(), "file")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDurableFileFailureAllowsRetry$")
	cmd.Env = append(os.Environ(), "LAUNCHER_FSIZE_TEST_FILE="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("limited writer: %s: %v", out, err)
	}
	must(t, durable(path, []byte("ok")))
	if durable(path, []byte("replacement")) == nil || string(read(t, path)) != "ok" {
		t.Fatal("existing file was overwritten or removed")
	}
}
