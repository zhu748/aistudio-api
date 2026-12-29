package nativeupdate

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestProxyPolicy(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "NO_PROXY"} {
		t.Setenv(name, "http://should-never-be-used.invalid:8181")
	}
	for _, input := range []string{"", "http://127.0.0.1:7890", "https://trusted-proxy.test:443", "http://[::1]:7890"} {
		t.Setenv(ProxyEnv, input)
		for _, launcher := range []bool{true, false} {
			tr := &http.Transport{}
			ConfigureNetwork(tr, launcher)
			for _, tc := range []struct {
				dest, bearer string
				allowed      bool
			}{
				{"https://api.github.com/repos/" + Repo, "test", !launcher},
				{"https://api.github.com/repos/" + Repo, "", true},
				{"https://ghcr.io/token", "", launcher},
				{"https://pkg-containers.githubusercontent.com/blob", "", launcher},
				{"https://pkg-containers.githubusercontent.com/blob", "test", false},
				{"https://ghcr.io.other.invalid", "", false},
				{"https://api.github.com:444", "", false},
				{"http://api.github.com", "", false},
				{"https://test@api.github.com", "", false},
				{"https://api.render.com", "", false},
				{"https://tuf-repo.github.com", "", false},
			} {
				req, err := http.NewRequest(http.MethodGet, tc.dest, nil)
				if err != nil {
					t.Fatal(err)
				}
				if tc.bearer != "" {
					req.Header.Set("Authorization", "Bearer "+tc.bearer)
				}
				got, err := tr.Proxy(req)
				if (err == nil) != tc.allowed || err == nil && ((got == nil) != (input == "") || got != nil && got.String() != input) {
					t.Fatalf("wrong route for %s (launcher=%t)", tc.dest, launcher)
				}
			}
		}
	}
	for _, input := range []string{"http://u:secret@localhost:7890", "https://localhost:7890?q=secret", "http://localhost:80#", "http://localhost:80/", "http://[local]:80", "http://:80", "http://host:0", "http://host:65536", "https://host", "file:///tmp/x", "socks5://localhost:1080", "http://local host:80", "http://bad..host:80", " http://localhost:80"} {
		t.Setenv(ProxyEnv, input)
		tr := &http.Transport{}
		ConfigureNetwork(tr, true)
		r, _ := http.NewRequest(http.MethodGet, "https://api.github.com", nil)
		if p, err := tr.Proxy(r); p != nil || !errors.Is(err, BadProxy) || strings.Contains(err.Error(), "secret") {
			t.Fatal("bad proxy accepted or leaked")
		}
	}
}

func TestSafeUpdateError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want Problem
	}{
		{&net.DNSError{Name: "hidden.invalid"}, DNS},
		{&tls.CertificateVerificationError{Err: errors.New("hidden")}, TLS},
		{errors.New("hidden"), Network},
		{ProxyDenied, ProxyDenied},
		{BadProxy, BadProxy},
	} {
		e := &url.Error{URL: "https://hidden.invalid?signed=hidden", Op: "Get", Err: tc.err}
		if p := ConnectionError(e); p != tc.want || LauncherReason(p.Error()) != p.Error() || strings.Contains(LauncherReason(e.Error()), "hidden") {
			t.Fatal("wrong or unsafe connection diagnosis")
		}
	}
	for _, p := range []Problem{AlreadyTried, UpdateBusy} {
		if got := LauncherReason(p.Error()); got != p.Error() {
			t.Fatalf("LauncherReason(%q) = %q", p, got)
		}
	}
}
