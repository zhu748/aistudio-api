// A loopback-only gateway stand-in, compiled from a disposable Git checkout.
// It uses the actual private control protocol and Go VCS build settings.
package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"aistudioapi/internal/nativeupdate"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", "127.0.0.1:"+os.Args[3])
	if err != nil {
		panic(err)
	}
	defer listener.Close()
	info, _ := debug.ReadBuildInfo()
	var sha string
	for _, v := range info.Settings {
		if v.Key == "vcs.revision" {
			sha = v.Value
		}
	}
	c, err := nativeupdate.Connect(sha)
	if err != nil {
		panic(err)
	}
	fail, _ := os.ReadFile("unhealthy")
	unhealthy := string(fail) == sha
	rejected := make(chan struct{}, 1)
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		if unhealthy {
			w.WriteHeader(http.StatusServiceUnavailable)
			// Exit only after the launcher has actually checked this failed
			// instance. A fixed sleep can end probation before its first probe.
			_ = http.NewResponseController(w).Flush()
			select {
			case rejected <- struct{}{}:
			default:
			}
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})}
	go srv.Serve(listener)
	ready := nativeupdate.Request{Action: "ready", Commit: sha}
	if unhealthy {
		go c.Call(ready)
		select {
		case <-rejected:
		case <-ctx.Done():
		}
		return
	}
	if r := c.Call(ready); r.Commit != sha || r.Tag == "" || r.Error != "" {
		panic("admission failed")
	}
	if target, err := os.ReadFile("request"); err == nil {
		if err := os.Rename("request", "requested"); err != nil {
			panic(err)
		}
		var digest string
		for _, action := range []string{"check", "prepare", "activate"} {
			r := c.Call(nativeupdate.Request{Action: action, Tag: "build-2", Commit: string(target), RunID: 102, Attempt: 1, Digest: digest})
			if action == "check" {
				digest = r.Digest
			}
			if r.Commit != string(target) || r.Error != "" {
				panic("request rejected: " + action)
			}
		}
	} else {
		// The status handshake doesn't return until the launcher has checked
		// the exact revision and liveness, and completed any cleanup.
		r := c.Call(nativeupdate.Request{Action: "status"})
		if r.Commit != sha || r.Error != "" {
			panic("status unavailable")
		}
		if err := os.WriteFile("result", []byte(sha+" "+r.Outcome), 0600); err != nil {
			panic(err)
		}
	}
	<-ctx.Done()
}
