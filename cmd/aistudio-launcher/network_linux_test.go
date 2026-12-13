//go:build amd64 || arm64

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aistudioapi/internal/nativeupdate"
)

type fakeNetwork func(*http.Request) (*http.Response, error)

func (f fakeNetwork) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInstallDiagnosis(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		err    error
		want   nativeupdate.Problem
	}{
		{"DNS", 0, &net.DNSError{Name: "secret.invalid"}, nativeupdate.DNS},
		{"network", 0, errors.New("secret"), nativeupdate.Network},
		{"quota", 403, nil, nativeupdate.RateLimit},
		{"rate", 429, nil, nativeupdate.RateLimit},
		{"access", 401, nil, nativeupdate.HTTP},
		{"json", 200, nil, nativeupdate.Metadata},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := launcher{base: t.TempDir(), client: &http.Client{Transport: fakeNetwork(func(*http.Request) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				h := make(http.Header)
				h.Set("X-RateLimit-Remaining", "0")
				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader("secret"))}, nil
			})}}
			err := l.install(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want.Error()) || !strings.Contains(err.Error(), "GitHub API") || strings.Contains(err.Error(), "secret") {
				t.Fatalf("incorrect or unsafe diagnosis: %v", err)
			}
			absent(t, l.base+"/state.json")
			absent(t, l.base+"/"+rootName)
			_, err = l.blob(t.Context(), "secret", layer{Digest: "sha256:" + strings.Repeat("1", 64), Size: 6})
			want := tc.want
			if tc.status == 200 {
				want = nativeupdate.Verification
			}
			if launcherError(err) != want.Error() {
				t.Fatalf("lost registry diagnosis: %v", err)
			}
		})
	}
}

func TestNativeInstallProxyRefused(t *testing.T) {
	var seen atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.RequestURI != "api.github.com:443" || r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "" {
			t.Error("unexpected proxy request")
		}
		seen.Add(1)
		http.Error(w, "secret", 407)
	}))
	defer proxy.Close()
	t.Setenv(nativeupdate.ProxyEnv, proxy.URL)
	t.Setenv("NO_PROXY", "*")
	l := launcher{base: t.TempDir(), client: releaseClient()}
	if err := l.install(t.Context()); err == nil || !strings.Contains(err.Error(), nativeupdate.ProxyDenied.Error()) || strings.Contains(err.Error(), "secret") || seen.Load() != 1 {
		t.Fatalf("CONNECT failure: %v (%d)", err, seen.Load())
	}
}

// The child only speaks to its private filter. The fake upstream answers
// locally and never connects to the requested authority.
func TestBootstrapFilter(t *testing.T) {
	if os.Getenv("TEST_TUF_CLIENT") == "1" {
		childTUF(t)
		return
	}
	var seen atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || (r.RequestURI != "tuf-repo-cdn.sigstore.dev:443" && r.RequestURI != "tuf-repo.github.com:443") || len(r.Header) != 0 {
			t.Error("unexpected upstream request or leaked header")
			w.WriteHeader(403)
			return
		}
		seen.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		var ping [4]byte
		if _, err = io.ReadFull(conn, ping[:]); err == nil && string(ping[:]) == "ping" {
			io.WriteString(conn, "pong")
		}
	}))
	defer up.Close()
	proxy, err := url.Parse(up.URL)
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBootstrapFilter$")
	cmd.Env = []string{"TEST_TUF_CLIENT=1", "GORACE=atexit_sleep_ms=0"}
	out, err := bootstrap(ctx, cmd, proxy)
	if err != nil || seen.Load() != 2 || !bytes.Contains(out, []byte("PASS")) {
		t.Fatalf("bootstrap: %v, requests: %d, output: %s", err, seen.Load(), out)
	}
	for _, entry := range cmd.Env {
		if raw, ok := strings.CutPrefix(entry, "HTTPS_PROXY="); ok {
			u, err := url.Parse(raw)
			must(t, err)
			if c, err := net.DialTimeout("tcp", u.Host, time.Second); err == nil {
				c.Close()
				t.Fatal("filter left listening")
			}
		}
	}
}

func childTUF(t *testing.T) {
	u, err := url.Parse(os.Getenv("HTTPS_PROXY"))
	must(t, err)
	if u.Hostname() != "127.0.0.1" || u.User == nil || os.Getenv("HTTPS_PROXY") != os.Getenv("HTTP_PROXY") {
		t.Fatal("missing private filter")
	}
	for _, tc := range []struct {
		method, target string
		auth, allowed  bool
	}{
		{"CONNECT", "tuf-repo.github.com:443", false, false},
		{"GET", "/", true, false},
		{"CONNECT", "api.github.com:443", true, false},
		{"CONNECT", "tuf-repo.github.com.evil.invalid:443", true, false},
		{"CONNECT", "tuf-repo.github.com:80", true, false},
		{"CONNECT", "tuf-repo.github.com:443", true, true},
		{"CONNECT", "tuf-repo-cdn.sigstore.dev:443", true, true},
	} {
		c, err := net.DialTimeout("tcp", u.Host, time.Second)
		must(t, err)
		c.SetDeadline(time.Now().Add(3 * time.Second))
		auth := "missing"
		if tc.auth {
			auth = base64.StdEncoding.EncodeToString([]byte(u.User.String()))
		}
		fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: localhost\r\nProxy-Authorization: Basic %s\r\nX-Private: fixture\r\n\r\n", tc.method, tc.target, auth)
		reader := bufio.NewReader(c)
		res, err := http.ReadResponse(reader, &http.Request{Method: tc.method})
		must(t, err)
		if (res.StatusCode == 200) != tc.allowed {
			t.Fatalf("unexpected result for %s", tc.target)
		}
		if tc.allowed {
			io.WriteString(c, "ping")
			var pong [4]byte
			_, err = io.ReadFull(reader, pong[:])
			must(t, err)
			if string(pong[:]) != "pong" {
				t.Fatal("tunnel was not transparent")
			}
		}
		c.Close()
	}
}
