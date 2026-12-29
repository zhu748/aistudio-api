//go:build linux && (amd64 || arm64)

// The opt-in launcher is installed separately. It is never updated over
// this channel and exposes no process-control or persistent network service.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"aistudioapi/internal/nativeupdate"
)

var errLayout = errors.New("unsafe launcher installation or ownership")

type state struct {
	Format             string
	Active             string
	Candidate, Cleanup *receipt
	Switching          bool
	High               int64
	Fingerprint        string
	Outcome            string
}

type launcher struct {
	base, port  string
	lock        *os.File
	fingerprint string
	verifier    func(manifest, []byte, []byte) error
	state       state
	current     release
	client      *http.Client
}

func owned(path string, dir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&0022 != 0 ||
		(dir && !info.IsDir()) || (!dir && (!info.Mode().IsRegular() || st.Nlink != 1)) ||
		info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return errLayout
	}
	return nil
}

func readPrivate(path string, max int64) ([]byte, error) {
	if err := owned(path, false); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(b)) > max {
		return nil, errLayout
	}
	return b, nil
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func durable(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		return err
	}
	return f.Sync()
}

func (l *launcher) save(s state) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	next := filepath.Join(l.base, ".state.tmp")
	f, err := os.OpenFile(next, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errLayout
	}
	if err := os.Rename(f.Name(), filepath.Join(l.base, "state.json")); err != nil {
		return err
	}
	l.state = s
	return syncPath(l.base)
}

func (l *launcher) load(init bool) error {
	if _, err := os.Lstat(filepath.Join(l.base, "release-key.pem")); !os.IsNotExist(err) {
		return errors.New("legacy key installation requires an explicit migration")
	}
	roots, err := readPrivate(filepath.Join(l.base, rootName), 1<<20)
	if err != nil || !validRoots(roots) {
		return errLayout
	}
	fingerprint := digest(roots)
	l.fingerprint = fingerprint
	path := filepath.Join(l.base, "state.json")
	if init {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return errors.New("already installed")
		}
		if _, err := os.Lstat(filepath.Join(l.base, ".state.tmp")); !os.IsNotExist(err) {
			return errLayout
		}
		seed := filepath.Join(l.base, "seed")
		r, err := l.local(seed)
		if err != nil {
			return err
		}
		target := filepath.Join(l.base, r.Tag)
		entries, err := os.ReadDir(seed)
		if err != nil || len(entries) != 3 {
			return errLayout
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			return errLayout
		}
		if err := os.Chmod(filepath.Join(seed, asset), 0500); err != nil {
			return err
		}
		// These files were supplied externally. Persist their bytes and the
		// executable mode before publishing the initial installation journal.
		for _, entry := range entries {
			if err := syncPath(filepath.Join(seed, entry.Name())); err != nil {
				return err
			}
		}
		if err := syncPath(filepath.Join(l.base, rootName)); err != nil {
			return err
		}
		if err := syncPath(seed); err != nil {
			return err
		}
		if err := os.Rename(seed, target); err != nil {
			return err
		}
		err = l.save(state{Format: stateFormat, Active: r.Tag, High: serial(r.Tag), Fingerprint: fingerprint, Outcome: "installed"})
		if err != nil && l.state.Active == "" {
			// No journal was published. Restore the seed for installCurrent's
			// cleanup so this version can be installed again after the error.
			return errors.Join(err, os.Rename(target, seed))
		}
		return err
	}
	data, err := readPrivate(path, 256<<10)
	var s state
	if err != nil || json.Unmarshal(data, &s) != nil || s.Format != stateFormat || s.Fingerprint != fingerprint || serial(s.Active) == 0 ||
		s.High < serial(s.Active) || s.Cleanup != nil && s.Candidate != nil || s.Switching && s.Candidate == nil {
		return errLayout
	}
	if _, err := l.slot(s.Active); err != nil {
		return err
	}
	l.state = s
	next := filepath.Join(l.base, ".state.tmp")
	if err := owned(next, false); err == nil {
		if err := os.Remove(next); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if s.Candidate != nil {
		return l.discard(s.Switching)
	}
	// A committed journal can survive an interrupted admission reply.
	// Serve retries retirement only after this gateway passes startup again.
	return nil
}

func acquire(base string) (*os.File, error) {
	if real, err := filepath.EvalSymlinks(base); err != nil || real != base || !filepath.IsAbs(base) || owned(base, true) != nil {
		return nil, errLayout
	}
	// Lock the inode of the private installation directory, not a replaceable PID file.
	dir, err := os.Open(base)
	if err != nil {
		return nil, err
	}
	if info, err := dir.Stat(); err != nil || info.Mode().Perm() != 0700 || syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		dir.Close()
		return nil, errors.New("installation busy or not private")
	}
	return dir, nil
}

func run(ctx context.Context, args []string) error {
	if len(args) != 1 || (args[0] != "install" && args[0] != "start") {
		return errors.New("usage: launcher install|start")
	}
	home, err := os.UserHomeDir()
	if err != nil || os.Getuid() == 0 || os.Geteuid() != os.Getuid() || owned(home, true) != nil {
		return errLayout
	}
	base := filepath.Join(home, ".aistudio-api")
	exe, err := os.Executable()
	if err != nil || exe != filepath.Join(base, "launcher") || owned(exe, false) != nil {
		return errLayout
	}
	lock, err := acquire(base)
	if err != nil {
		return err
	}
	defer lock.Close()
	l := &launcher{base: base, client: releaseClient(), lock: lock}
	if args[0] == "install" {
		if err := l.install(ctx); err != nil {
			return err
		}
		fmt.Println("Verified and installed", l.state.Active)
		return nil
	}
	if err := l.load(false); err != nil {
		return err
	}
	if strings.TrimSpace(os.Getenv("AISTUDIO_WEB_PASSWORD")) == "" {
		return errors.New("admin password required")
	}
	for _, name := range []string{nativeupdate.ControlEnv, "AISTUDIO_DISTRIBUTION", "RENDER", "AISTUDIO_STATIC_DIR", "AISTUDIO_DUMP_DIR", "AISTUDIO_TMP_DIR", "AISTUDIO_IMAGE_REVISION", "AISTUDIO_CONFIG_FILE", "AISTUDIO_DATA_DIR", "AISTUDIO_ACCOUNTS_DIR", "AISTUDIO_AUTH_FILE", "AISTUDIO_ROTATOR_STATE_FILE", "AISTUDIO_STATS_FILE"} {
		if os.Getenv(name) != "" {
			return errors.New("incompatible deployment or path override")
		}
	}
	port := os.Getenv("AISTUDIO_PORT")
	if port == "" {
		port = "8080"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1024 || n > 65535 || strconv.Itoa(n) != port {
		return errors.New("invalid service port")
	}
	l.port = port
	dir := filepath.Join(base, "runtime")
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if err := owned(dir, true); err != nil {
		return err
	}
	return l.serve(ctx)
}

func main() {
	runtime.LockOSThread() // Linux Pdeathsig is tied to the creating thread.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "launcher:", err)
		os.Exit(1)
	}
}
