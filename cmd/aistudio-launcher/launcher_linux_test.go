//go:build amd64 || arm64

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
	binary []byte
}

func (f fixtureRelease) RoundTrip(req *http.Request) (*http.Response, error) {
	prefix := "https://github.com/" + nativeupdate.Repo + "/releases/download/" + f.Tag + "/" + asset
	data, ok := map[string][]byte{prefix: f.binary, prefix + ".json": f.raw, prefix + ".json.sig": f.sig}[req.URL.String()]
	if !ok || req.Method != "GET" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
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
		m := manifest{1, 1, nativeupdate.Repo, tag, runtime.GOOS, runtime.GOARCH, sha, hex.EncodeToString(h[:]), int64(len(b))}
		raw, err := json.Marshal(m)
		must(t, err)
		return fixtureRelease{release{m, raw, ed25519.Sign(priv, raw)}, b}
	}
	return priv, build("v1"), build("v2")
}

func installFixture(t *testing.T, priv ed25519.PrivateKey, old, next fixtureRelease) *launcher {
	t.Helper()
	base := t.TempDir()
	must(t, os.Chmod(base, 0700))
	must(t, os.Mkdir(filepath.Join(base, "runtime"), 0700))
	must(t, durable(filepath.Join(base, "runtime", "accounts.db"), []byte("preserve")))
	seed := filepath.Join(base, "seed")
	must(t, os.Mkdir(seed, 0700))
	pub, err := x509.MarshalPKIXPublicKey(priv.Public())
	must(t, err)
	must(t, durable(filepath.Join(base, "release-key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})))
	for suffix, b := range map[string][]byte{"": old.binary, ".json": old.raw, ".json.sig": old.sig} {
		must(t, durable(filepath.Join(seed, asset+suffix), b))
	}
	l := &launcher{base: base, client: &http.Client{Transport: next}}
	must(t, l.load(true))
	if l.load(true) == nil {
		t.Fatal("reinstalled over existing state")
	}
	must(t, l.load(false))
	l.current = old.release
	return l
}

func TestSignedNativeLifecycle(t *testing.T) {
	priv, old, next := testReleases(t)
	t.Run("reject-wrong-signature-platform-version", func(t *testing.T) {
		l := installFixture(t, priv, old, next)
		if _, err := signed(l.key, next.raw, old.sig); err == nil {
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
			if _, err := signed(l.key, raw, ed25519.Sign(priv, raw)); err == nil {
				t.Fatal("accepted unsupported manifest")
			}
		}
		for _, tag := range []string{"v0", "v1", "v01", "latest", "../../anything"} {
			if _, err := l.candidate(t.Context(), tag); err == nil {
				t.Fatal("allowed rollback")
			}
		}
		if err := l.stage(next.release, func(w io.Writer) error { _, err := w.Write(old.binary); return err }); err == nil {
			t.Fatal("accepted wrong digest")
		}
		must(t, l.discard(false))
		absent(t, filepath.Join(l.base, ".stage-v2"))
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
	t.Run("lost-private-ack", func(t *testing.T) {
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
		q := nativeupdate.Request{Action: "prepare", Tag: next.Tag, Commit: next.Commit}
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
			l := installFixture(t, priv, old, next)
			lock, err := acquire(l.base)
			must(t, err)
			defer lock.Close()
			l.lock = lock
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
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
			go func() { done <- l.serve(ctx) }()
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
			absent(t, filepath.Join(l.base, ".stage-v2"))
			if string(read(t, filepath.Join(runtimeDir, "accounts.db"))) != "preserve" {
				t.Fatal("data changed")
			}
		})
	}
	for _, phase := range []string{"prepared", "probation", "committed", "partial-cleanup", "cleanup-warning"} {
		t.Run(phase, func(t *testing.T) {
			l := installFixture(t, priv, old, next)
			_, err := l.prepare(t.Context(), nativeupdate.Request{Tag: next.Tag, Commit: next.Commit})
			must(t, err)
			if _, err := l.candidate(t.Context(), next.Tag); err == nil {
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
			l = &launcher{base: l.base}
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
	for _, host := range []string{"github.com", "release-assets.githubusercontent.com", "release-assets.githubusercontent.com.evil.invalid", "elsewhere.invalid"} {
		req := &http.Request{URL: &url.URL{Scheme: "https", Host: host}, Header: make(http.Header)}
		req.Header.Set("Referer", "sensitive")
		err := client.CheckRedirect(req, []*http.Request{{}})
		if (err == nil) != (host == "release-assets.githubusercontent.com") || (err == nil && req.Referer() != "") {
			t.Fatalf("bad redirect policy %q", host)
		}
	}
}
