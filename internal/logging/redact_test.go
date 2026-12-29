package logging

import (
	"strings"
	"testing"
)

// Cases mirror the Python redaction test-suite expectations
// (tests/unit/test_security_hardening.py spans) so both implementations
// mask identical spans.
func TestRedactText(t *testing.T) {
	cases := []struct{ in, want string }{
		// URL userinfo (all schemes, incl. RFC 7065 no-slash bridge form)
		{"turn://user:pass@turn.example.com:3478?realm=x", "turn://***@turn.example.com:3478?realm=x"},
		{"socks5://u:p@127.0.0.1:1080", "socks5://***@127.0.0.1:1080"},
		{"socks5h://u:p@h:1", "socks5h://***@h:1"},
		{"https://a:b@example.com/", "https://***@example.com/"},
		{"sstp:vpn:secret@vpn.example.com:443", "sstp://***@vpn.example.com:443"},
		// api-key path / query secrets
		{"GET /api-keys/akh_superuser_123 failed", "GET /api-keys/*** failed"},
		{"?key=AIzaSyABCDEF", "?key=***"},
		{"&api_key=xyz&x=1", "&api_key=***"},
		{"?access_token=tok", "?access_token=***"},
		// headers
		{"Authorization: SAPISIDHASH 123/456", "Authorization: ***"},
		{"header Bearer eyJhb.abc.def", "header Bearer ***"},
		{"Cookie: HSID=Ab1; SSID=Cd2", "Cookie: ***"},
		{"Set-Cookie: NID=123=abc", "Set-Cookie: ***"},
		// bare userinfo (hand-edited config form)
		{"user:secret@proxy.example.com:1080", "***@proxy.example.com:1080"},
		{"proxy user:secret@10.0.0.1", "proxy ***@10.0.0.1"},
		// emails stay intact (no host:port / terminator shape)
		{"mail from zhu748@example.com ok", "mail from zhu748@example.com ok"},
		// named secrets
		{"password=hunter2", "password=***"},
		{"SAPISID: ABC123xyz", "SAPISID: ***"},
		{"HSID=Ab12Cd", "HSID=***"},
		{"refresh_token=tok123", "refresh_token=***"},
		{"no secrets here", "no secrets here"},
		{"GET /API-KEYſ/fixture", "GET /API-KEYſ/***"},
		{"PROXY-AUTHORIZATION: demo", "PROXY-AUTHORIZATION: ***"},
		{"SET-COOKiE: x=y", "SET-COOKiE: ***"},
		{"field beARer\ffixture", "field beARer\f***"},
		{"SID=", "SID="},
		{"SID==", "SID=***"},
	}
	for _, c := range cases {
		if got := RedactText(c.in); got != c.want {
			t.Errorf("RedactText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestRedactBareUserinfoBoundaries(t *testing.T) {
	// preceded by '/' (inside a larger token): the lookbehind blocks it
	if got := RedactText("x/y:z@h.io"); got != "x/y:z@h.io" {
		t.Errorf("got %q, want unchanged", got)
	}
	// greedy leftmost match starts at 0, so no preceding char applies — same
	// as the Python lookbehind (verified against the reference implementation)
	for _, c := range []struct{ in, want string }{
		{"abcuser:pass@host.com", "***@host.com"},
		{"a.b:user@h.io", "***@h.io"},
		{"a-b:c@h.io", "***@h.io"},
		{"user:pass@host.com.", "***@host.com."}, // trailing dot is part of [\w.-]+
	} {
		if got := RedactText(c.in); got != c.want {
			t.Errorf("RedactText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
func TestRedactJSONCredentialAtSnapshotBoundary(t *testing.T) {
	for _, input := range []string{
		`{"password":"fixture-secret`,
		`{"password":"fixture-secret\`,
		`{"password":"fixture-secret","message":"next"}`,
	} {
		got := RedactText(input)
		if strings.Contains(got, "fixture-secret") || !strings.Contains(got, `"password":"***"`) {
			t.Fatalf("credential remains in redacted form: %q", got)
		}
	}
}

func TestMaskJSONBytesAndMaskEmail(t *testing.T) {
	raw := []byte(`{"apiKey":"secret-k","nextPageToken":"page-123","max_tokens":1024,"pagePassword":"p1","nested":{"refresh_token":"rt","note":"Bearer tok-xyz"}}`)
	masked, ok := MaskJSONBytes(raw)
	if !ok {
		t.Fatalf("MaskJSONBytes failed")
	}
	s := string(masked)
	for _, secret := range []string{"secret-k", "p1", "rt", "tok-xyz"} {
		if strings.Contains(s, secret) {
			t.Fatalf("masked JSON still contains secret %q: %s", secret, s)
		}
	}
	if !strings.Contains(s, `"nextPageToken":"page-123"`) || !strings.Contains(s, `"max_tokens":1024`) {
		t.Fatalf("safe telemetry fields were unexpectedly altered: %s", s)
	}
	if got := MaskEmail("user123@gmail.com"); got != "u***3@gmail.com" {
		t.Fatalf("MaskEmail = %q, want u***3@gmail.com", got)
	}
	if got := MaskEmail("ab@example.com"); got != "a***@example.com" {
		t.Fatalf("MaskEmail(short) = %q, want a***@example.com", got)
	}
}

func BenchmarkRedactDiagnosticText(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"console", "GET /api/requests 246.405µs"},
		{"ordinary", "generation complete: 1487 ms, account fixture, processed 305 tokens"},
		{"long_plain", strings.Repeat("request finished: worker=local status=success elapsed=0.213s 输出完成。 ", 120)},
		{"synthetic_credentials", "GET https://user:fixture-token@localhost/path?key=fixture-key\nAuthorization: Bearer fixture-token\nCookie: SID=fixture-cookie\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.text)))
			for b.Loop() {
				_ = RedactText(tc.text)
			}
		})
	}
}

func TestMaskJSONRespectsInputOwnership(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`[{"pass\u0077ord":{"x":"fixture"},"note":"Bearer fixture","id":9007199254740993}]`,
			`[{"id":9007199254740993,"note":"Bearer ***","password":"***"}]`},
		{`["plain",null,true,-0.00,[],{}]`, `["plain",null,true,-0.00,[],{}]`},
	} {
		raw := []byte(tc.input)
		masked, ok := MaskJSONBytes(raw)
		if !ok || string(masked) != tc.want || string(raw) != tc.input {
			t.Fatalf("masked bytes: %s (%t), input: %s", masked, ok, raw)
		}
		clear(raw)
		if string(masked) != tc.want {
			t.Fatal("result aliases caller's buffer")
		}
	}
}

func TestMaskJSONNestedAndScalarValues(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`"Bearer fixture"`, `"Bearer ***"`},
		{`1.25e+900`, `1.25e+900`},
		{`null`, `null`},
		{`{"a":[["Bearer fixture",{"password":false}],{"password":null}]}`,
			`{"a":[["Bearer ***",{"password":"***"}],{"password":"***"}]}`},
	} {
		if got, ok := MaskJSONBytes([]byte(tc.input)); !ok || string(got) != tc.want {
			t.Errorf("mask %s = %s (%t), want %s", tc.input, got, ok, tc.want)
		}
	}
}

func TestRedactProxyCredentialForms(t *testing.T) {
	for _, input := range []string{
		"proxy.example.com:1080:fixture-user:fixture-password",
		"proxy.example.com:1080:fixture-user:password with a fixture-password suffix",
		"127.0.0.1:80:fixture-user:fixture-password",
		"configured proxy localhost:8080:fixture-user:fixture-password",
		"fixture-user:fixture-password@[::1]:8080",
		"configured fixture-user:fixture-password@[2001:db8::1]:443",
	} {
		got := RedactText(input)
		if strings.Contains(got, "fixture-user") || strings.Contains(got, "fixture-password") {
			t.Errorf("proxy credentials survived: %q", got)
		}
	}
}

// The fast prefilters may admit extra candidates but must never hide a
// credential the complete expression used to recognize.
func TestRedactionPrefiltersAdmitAllCredentialForms(t *testing.T) {
	names := []string{"password", "passwd", "secret", "api_key", "API-KEY", "access_token", "refresh-token", "sessiontoken",
		"SAPISIDHASH", "SAPIſID", "__Secure-1PAPISID", "__Secure-3PSIDTſ", "__Secure-1PSIDCC", "__Host-3PLSID",
		"__Host-GAPſ", "__Secure-STRP", "__Secure-OSID", "OSID", "LSID", "HSID", "SSID", "APISID", "SIDCC", "NID", "SID"}
	for _, name := range names {
		for _, sep := range []string{":", "=", " \t=", "\n:"} {
			for _, candidate := range []string{strings.ToLower(name), strings.ToUpper(name), name} {
				text := "ordinary field=x | " + candidate + sep + "fixture"
				if !namedSecretRe.MatchString(text) || !hasCredentialSuffix(text, ":=", namedSecretSuffixes[:]...) || strings.Contains(RedactText(text), "fixture") {
					t.Errorf("named credential not protected: %q", text)
				}
			}
		}
	}
	for _, tc := range []struct{ header, suffix string }{
		{"Authorization", "on"}, {"PROXY-AUTHORIZATION", "on"}, {"CooKie", "ie"}, {"Set-Cookie", "ie"},
	} {
		text := tc.header + ": fixture"
		if !hasCredentialSuffix(text, ":", tc.suffix) || strings.Contains(RedactText(text), "fixture") {
			t.Errorf("header credential not protected: %q", text)
		}
	}
	for _, text := range []string{"proxy:1:user:pass", "a.example:65535:user:pass", "before proxy:8080:u:p after", "host:80:user:password with spaces"} {
		if !hasProxyPortSeparator(text) || !colonProxyRe.MatchString(text) {
			t.Errorf("proxy prefilter rejected %q", text)
		}
	}
}
