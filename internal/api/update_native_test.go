package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aistudioapi/internal/nativeupdate"
)

type mockLauncher struct {
	called           []string
	activation       *nativeupdate.Reply
	corrupt          string
	cleanup          bool
	started, proceed chan struct{}
}

func (c *mockLauncher) Call(q nativeupdate.Request) nativeupdate.Reply {
	c.called = append(c.called, q.Action)
	if q.Action == c.corrupt {
		return nativeupdate.Reply{Error: "invalid"}
	}
	if q.Action == "activate" && c.activation != nil {
		return *c.activation
	}
	if q.Action == "status" || q.Action == "ready" {
		return nativeupdate.Reply{Tag: "build-1", Commit: updateOld, Outcome: "installed", CleanupPending: c.cleanup}
	}
	if q.Action == "prepare" && c.started != nil {
		close(c.started)
		<-c.proceed
	}
	if q.Action != "cancel" && (q.Tag != "build-2" || q.Commit != updateNew || q.RunID != 81 || q.Attempt != 1 || (q.Action == "prepare" && q.Digest != strings.Repeat("d", 64))) {
		panic("client controls the target")
	}
	return nativeupdate.Reply{Tag: "build-2", Commit: updateNew, Digest: strings.Repeat("d", 64)}
}

func nativeFixture(t *testing.T) (*mockUpdate, *mockLauncher) {
	t.Helper()
	f := updateFixture(t)
	t.Setenv("RENDER", "")
	f.fault = "native"
	f.server.updates.info.installedBuild = installedBuild{Mode: "standalone", Source: "vcs", Commit: updateOld, Platform: "linux/amd64"}
	link := &mockLauncher{}
	f.server.native = link
	return f, link
}

func (f *mockUpdate) nativeProof() string {
	f.t.Helper()
	var info updateInfo
	raw := f.do("/check", "{}", 200)
	if json.Unmarshal([]byte(raw), &info) != nil || info.Native == nil || info.Native.Commit != updateOld || info.Check == nil ||
		info.Check.Native == nil || info.Check.Native.Commit != updateNew || info.Check.Native.Tag != "build-2" || info.Check.Native.Confirmation == "" || info.Check.Confirmation != "" {
		f.t.Fatalf("bad native offer: %s", raw)
	}
	return fmt.Sprintf(`{"confirmation":"%s","target":"%s","accept_restart":true}`, info.Check.Native.Confirmation, updateNew)
}

func TestNativeProbation(t *testing.T) {
	f, link := nativeFixture(t)
	s := f.server
	expected := updateNew
	s.nativeStarting.Store(&expected)
	get := func(path string, code int) {
		t.Helper()
		if rec := f.admin("GET", path, nil, updateOrigin, f.session); rec.Code != code {
			t.Fatalf("%s returned %d, want %d", path, rec.Code, code)
		}
	}
	get("/healthz", 200)
	get("/api/updates", 503)
	get("/api/ready", 503)
	if rec := f.admin("POST", "/auth/session", strings.NewReader(`{"password":"admin-test"}`), updateOrigin, ""); rec.Code != 503 {
		t.Fatal("issued session during probation")
	}
	if s.AwaitNative() == nil {
		t.Fatal("accepted another commit")
	}
	get("/api/updates", 503)
	current := updateOld
	s.nativeStarting.Store(&current)
	link.corrupt = "ready"
	if s.AwaitNative() == nil {
		t.Fatal("accepted failed readiness reply")
	}
	get("/api/updates", 503)
	link.corrupt = ""
	if err := s.AwaitNative(); err != nil {
		t.Fatal(err)
	}
	get("/api/updates", 200)
}

func TestNativeNetworkDiagnostics(t *testing.T) {
	f, _ := nativeFixture(t)
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.RequestURI != "api.github.com:443" || r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "" {
			t.Error("unexpected proxy request")
		}
		calls.Add(1)
		http.Error(w, "private-failure", 407)
	}))
	defer proxy.Close()
	t.Setenv(nativeupdate.ProxyEnv, proxy.URL)
	dir, secrets := t.TempDir(), t.TempDir()
	if newUpdateManager(dir, secrets, false).client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("unmanaged client inherited the native proxy")
	}
	m := newUpdateManager(dir, secrets, true)
	m.info.installedBuild = f.server.updates.info.installedBuild
	m.token.value = testGH
	f.server.updates = m
	result := f.do("/check", "{}", 200)
	if calls.Load() != 1 || !strings.Contains(result, nativeupdate.ProxyDenied.Error()) || strings.Contains(result, "private-failure") || strings.Contains(result, proxy.URL) || strings.Contains(result, testGH) {
		t.Fatal("unsafe or missing diagnostic")
	}
}

func TestNativeUpdateWithoutBranchMetadata(t *testing.T) {
	f, _ := nativeFixture(t)
	f.fault = "native-no-main"
	res := f.do("/check", "{}", 200)
	if strings.Contains(res, "confirmation") || f.server.updates.info.Check.Head != "" || f.writes.Load() != 0 {
		t.Fatal("unexpected branch or deployment")
	}
}

func TestNativeOfferRequiresCurrentStatus(t *testing.T) {
	for _, path := range []string{"", "/check"} {
		for _, cleanup := range []bool{false, true} {
			f, link := nativeFixture(t)
			proof := f.nativeProof()
			remote := f.calls.Load()
			link.cleanup = cleanup
			if !cleanup {
				link.corrupt = "status"
			}
			var info updateInfo
			data := f.do(path, "{}", 200)
			if json.Unmarshal([]byte(data), &info) != nil || info.Native == nil || info.Check == nil ||
				info.Check.Native != nil || info.Check.Reason == "" || info.Check.Head != updateNew || f.calls.Load() != remote {
				t.Errorf("cached offer inconsistent with current launcher status: %s", data)
			}
			link.corrupt, link.cleanup = "", false
			f.do("/native-apply", proof, 409)
			if strings.Contains(strings.Join(link.called, ","), "prepare") {
				t.Error("revoked offer used after launcher recovery")
			}
		}
	}
}

func TestNativeActivationRefusals(t *testing.T) {
	const legacy = "本机程序已变化，未切换。"
	for _, tc := range []struct {
		name, tag, commit, message string
		want                       int
	}{
		{"storage", "build-1", updateOld, nativeupdate.Storage.Error(), 409},
		{"verification", "build-1", updateOld, nativeupdate.Verification.Error(), 409},
		{"legacy", "build-1", updateOld, legacy, 409},
		{"other-tag", "build-2", updateOld, legacy, 502},
		{"other-commit", "build-1", updateNew, legacy, 502},
		{"unknown", "build-1", updateOld, legacy + "unknown", 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, link := nativeFixture(t)
			proof := f.nativeProof()
			link.activation = &nativeupdate.Reply{Tag: tc.tag, Commit: tc.commit, Error: tc.message}
			res := f.do("/native-apply", proof, tc.want)
			if (tc.want == 409 && !strings.Contains(res, tc.message)) ||
				(tc.want == 502 && (!strings.Contains(res, "状态未知") || strings.Contains(res, tc.message))) ||
				f.server.updateGuard.submitting {
				t.Fatal("incorrect refusal or admission remained blocked", res)
			}
			f.do("", "", 200)
		})
	}
}

func TestNativeUpdateAdmission(t *testing.T) {
	f, link := nativeFixture(t)
	proof := f.nativeProof()
	link.started, link.proceed = make(chan struct{}), make(chan struct{})
	const path = "/native-apply"
	if f.request(path, proof, "https://elsewhere.invalid", f.session).Code != 403 || f.request(path, proof, updateOrigin, "").Code != 401 {
		t.Fatal("missing admin/origin check")
	}
	f.do(path, strings.ReplaceAll(proof, updateNew, updateOld), 409)
	f.do(path, strings.ReplaceAll(proof, "true", "false"), 409)
	f.do("/apply", proof, 409)
	f.fault = "304"
	done := make(chan string, 1)
	go func() { done <- f.do(path, proof, 202) }()
	select {
	case <-link.started:
	case <-time.After(2 * time.Second):
		t.Fatal("not staged")
	}
	f.do(path, proof, 409)
	close(link.proceed)
	if res := <-done; !strings.Contains(res, `"state":"restarting"`) || !strings.Contains(res, updateNew) {
		t.Fatal("premature success or wrong receipt", res)
	}
	f.do(path, proof, 409)
	if strings.Count(strings.Join(link.called, ","), "activate") != 1 || f.writes.Load() != 0 {
		t.Fatal(link.called)
	}
}

func TestNativeUpdateUnavailable(t *testing.T) {
	for _, mode := range []string{"unmanaged", "dirty", "unknown", "docker", "working", "bad-workflow", "wrong-head", "wrong-attempt", "missing-job", "diverged", "fork", "bad-signature", "broken-launcher", "expired", "busy", "changed", "delay", "corrupt", "no-ack"} {
		t.Run(mode, func(t *testing.T) {
			f, link := nativeFixture(t)
			m := f.server.updates
			offerMustFail := true
			switch mode {
			case "unmanaged":
				f.server.native = nil
			case "dirty":
				m.info.Modified = true
			case "unknown":
				m.info.Source = "unknown"
				m.info.Commit = ""
			case "docker":
				m.info.Mode = "docker"
			case "working", "bad-workflow", "wrong-head", "wrong-attempt", "missing-job", "diverged", "fork":
				f.fault = mode
			case "bad-signature":
				link.corrupt = "check"
			case "broken-launcher":
				link.corrupt = "status"
			default:
				offerMustFail = false
				proof := f.nativeProof()
				code := 409
				switch mode {
				case "expired":
					m.info.Check.CheckedAt = time.Now().Add(-3 * time.Minute)
				case "busy":
					f.server.active = 1
				case "delay":
					f.server.updateGuard.edits = 1
				case "changed":
					f.fault = "changed"
				case "corrupt":
					link.corrupt = "prepare"
				case "no-ack":
					link.corrupt = "activate"
					code = 502
				}
				f.do("/native-apply", proof, code)
				f.do("/native-apply", proof, 409)
				if (mode == "busy" || mode == "delay" || mode == "changed") && !strings.Contains(strings.Join(link.called, " "), "cancel") {
					t.Fatal("candidate left on disk")
				}
				if f.server.updateGuard.submitting {
					t.Fatal("admission blocked after rejection")
				}
				if mode == "no-ack" {
					return
				}
			}
			if offerMustFail && strings.Contains(f.do("/check", "{}", 200), "confirmation") {
				t.Fatal("unsafe update offer")
			}
			if strings.Contains(strings.Join(link.called, " "), "activate") || f.writes.Load() != 0 {
				t.Fatal(link.called)
			}
		})
	}
}
