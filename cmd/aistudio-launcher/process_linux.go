//go:build linux && (amd64 || arm64)

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"aistudioapi/internal/nativeupdate"
)

type process struct {
	cmd  *exec.Cmd
	conn net.Conn
	dec  *json.Decoder
	enc  *json.Encoder
	done chan struct{}
	err  error
}

func (p *process) stop() error {
	p.conn.Close()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
		return p.err
	case <-time.After(20 * time.Second):
		// Only our own unreaped child, never a PID read from disk or the network.
		_ = p.cmd.Process.Kill()
		<-p.done
		return errors.New("gateway shutdown timed out")
	}
}

func (l *launcher) slot(tag string) (release, error) {
	if serial(tag) == 0 {
		return release{}, errRelease
	}
	dir := filepath.Join(l.base, tag)
	r, err := l.local(dir)
	if err != nil {
		return release{}, err
	}
	file, err := os.Lstat(filepath.Join(dir, asset))
	if err != nil || file.Mode().Perm() != 0500 || r.Tag != tag {
		return release{}, errRelease
	}
	return r, nil
}

func (l *launcher) matches(expected release) bool {
	r, err := l.slot(expected.Tag)
	return err == nil && r.manifest == expected.manifest
}

func (l *launcher) start(ctx context.Context, tag string) (*process, error) {
	r, err := l.slot(tag)
	if err != nil {
		return nil, err
	}
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	a, b := os.NewFile(uintptr(pair[0]), "launcher"), os.NewFile(uintptr(pair[1]), "gateway")
	conn, err := net.FileConn(a)
	a.Close()
	if err != nil {
		b.Close()
		return nil, err
	}
	cmd := exec.Command(filepath.Join(l.base, tag, asset), "server", "--port", l.port)
	cmd.Env = append(os.Environ(), nativeupdate.ControlEnv+"=1")
	cmd.Dir = filepath.Join(l.base, "runtime")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{b}
	// Inherit the locked directory too. If the parent dies unexpectedly,
	// a replacement launcher cannot open the same state until this child exits.
	if l.lock != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, l.lock)
	}
	err = cmd.Start()
	b.Close()
	if err != nil {
		conn.Close()
		return nil, err
	}
	p := &process{cmd: cmd, conn: conn, dec: json.NewDecoder(conn), enc: json.NewEncoder(conn), done: make(chan struct{})}
	go func() { p.err = cmd.Wait(); close(p.done); conn.Close() }()
	healthy := false
	defer func() {
		if !healthy {
			_ = p.stop()
		}
	}()
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	wake := context.AfterFunc(startup, func() { conn.Close() })
	defer wake()
	var q nativeupdate.Request
	if p.dec.Decode(&q) != nil || q.Action != "hello" || q.Commit != r.Commit || p.enc.Encode(nativeupdate.Reply{Commit: r.Commit}) != nil {
		return nil, errors.New("gateway version handshake failed")
	}
	// Require the serving gateway to be waiting behind its traffic gate.
	// Reply only after probation and the active-slot decision in serve.
	var ready nativeupdate.Request
	if p.dec.Decode(&ready) != nil || ready.Action != "ready" || ready.Commit != r.Commit {
		return nil, errors.New("gateway admission handshake failed")
	}
	// The gateway sends hello after binding its configured listener. Do not
	// send the management password (or other credentials) to a local port.
	if !l.healthy(startup, p) || !wake() || startup.Err() != nil {
		return nil, errors.New("gateway health check failed")
	}
	healthy = true
	l.current = r
	return p, nil
}

func (l *launcher) healthy(ctx context.Context, p *process) bool {
	client := http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	passes := 0
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+l.port+"/healthz", nil)
		if err != nil {
			return false
		}
		res, err := client.Do(req)
		if err == nil {
			var health struct{ Status string }
			ok := res.StatusCode == 200 && json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&health) == nil && health.Status == "ok"
			res.Body.Close()
			if !ok {
				passes = 0
			} else {
				passes++
			}
			if passes >= 4 {
				select {
				case <-p.done:
					return false
				default:
					return true
				}
			}
		} else {
			passes = 0
		}
		select {
		case <-ctx.Done():
			return false
		case <-p.done:
			return false
		case <-time.After(350 * time.Millisecond):
		}
	}
}

func (l *launcher) prepare(ctx context.Context, q nativeupdate.Request) (release, error) {
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	r, err := l.candidate(ctx, q)
	if err != nil {
		return release{}, err
	}
	if r.Commit != q.Commit {
		return release{}, errRelease
	}
	if l.current.Tag != l.state.Active || !l.matches(l.current) {
		return release{}, errRelease
	}
	err = l.stage(r.release, func(w io.Writer) error { return l.downloadBinary(ctx, r, w) })
	return r.release, err
}

func launcherError(err error) string {
	var p nativeupdate.Problem
	if errors.As(err, &p) {
		return nativeupdate.LauncherReason(p.Error())
	}
	return nativeupdate.Storage.Error()
}

func (l *launcher) handle(ctx context.Context, p *process) string {
	stop := context.AfterFunc(ctx, func() { p.conn.Close() })
	defer stop()
	var prepared release
	for {
		var q nativeupdate.Request
		if p.dec.Decode(&q) != nil || ctx.Err() != nil {
			return ""
		}
		reply := nativeupdate.Reply{Tag: l.current.Tag, Commit: l.current.Commit}
		switch q.Action {
		case "status":
		case "check":
			check, cancel := context.WithTimeout(ctx, 25*time.Second)
			candidate, err := l.candidate(check, q)
			cancel()
			if err != nil {
				reply.Error = launcherError(err)
			} else {
				reply.Tag, reply.Commit, reply.Digest = candidate.Tag, candidate.Commit, candidate.ociDigest
			}
		case "prepare":
			r, err := l.prepare(ctx, q)
			if err != nil {
				if l.state.Candidate != nil {
					_ = l.discard(false)
				}
				prepared = release{}
				reply.Error = launcherError(err)
			} else {
				prepared = r
				reply.Tag, reply.Commit = r.Tag, r.Commit
			}
		case "cancel":
			if l.state.Candidate != nil {
				_ = l.discard(false)
			}
			prepared = release{}
		case "activate":
			if prepared.Tag == "" || q.Tag != prepared.Tag || q.Commit != prepared.Commit || q.RunID != prepared.RunID || q.Attempt != prepared.Attempt {
				return ""
			}
			// The administrator's final admission checks run after staging. Verify
			// the candidate and rollback slot again before stopping anything.
			// Keep Active pointing to the prior signed slot until probation passes.
			s := l.state
			s.Switching, s.High = true, serial(prepared.Tag)
			if !l.matches(l.current) || !l.matches(prepared) {
				reply.Error = nativeupdate.Verification.Error()
			} else if err := l.save(s); err != nil {
				reply.Error = nativeupdate.Storage.Error()
			}
			if reply.Error != "" {
				// A failed directory sync can leave the renamed journal visible.
				// Recover as on restart, but keep the prior gateway's link alive.
				_ = l.discard(l.state.Switching)
				prepared = release{}
				break
			}
			// If the current gateway gave up waiting it can admit work again.
			// Never stop it after a failed handoff.
			if p.enc.Encode(nativeupdate.Reply{Tag: prepared.Tag, Commit: prepared.Commit}) != nil {
				return ""
			}
			return prepared.Tag
		default:
			return ""
		}
		// Storage failures can change cleanup and outcome during this request.
		reply.Outcome, reply.CleanupPending = l.state.Outcome, l.state.Cleanup != nil
		if p.enc.Encode(reply) != nil {
			return ""
		}
	}
}

func (l *launcher) serve(ctx context.Context) error {
	p, err := l.start(ctx, l.state.Active)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	retireOld := l.state.Cleanup != nil
	for {
		if p.enc.Encode(nativeupdate.Reply{Tag: l.current.Tag, Commit: l.current.Commit}) != nil {
			_ = p.stop()
			if ctx.Err() != nil {
				return nil
			}
			return errors.New("gateway admission failed")
		}
		if retireOld {
			l.retryCleanup()
			retireOld = false
		}
		target := l.handle(ctx, p)
		if target == "" {
			// A broken private control channel must not restart a healthy gateway.
			p.conn.Close()
			if l.state.Candidate != nil {
				_ = l.discard(l.state.Switching)
			}
			select {
			case <-ctx.Done():
			case <-p.done:
				if ctx.Err() == nil {
					return errors.New("gateway exited")
				}
				return nil
			}
		}
		err := p.stop()
		if ctx.Err() != nil {
			return nil
		}
		old := l.current
		if err == nil {
			p, err = l.start(ctx, target)
		}
		if err == nil {
			if err = l.commit(old); err == nil {
				retireOld = true
				continue
			}
			if l.state.Active == target {
				// Rename succeeded but the directory sync did not. Keep both slots;
				// the next boot will honor whichever journal survived the crash.
				continue
			}
			_ = p.stop()
		}
		if ctx.Err() != nil {
			return nil
		}
		_ = l.discard(true) // Even an unwritable journal must not prevent recovery.
		p, err = l.start(ctx, l.state.Active)
		if err != nil {
			return errors.New("prior signed gateway failed to restart; operator intervention required")
		}
	}
}
