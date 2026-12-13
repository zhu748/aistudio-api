//go:build linux && (amd64 || arm64)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"aistudioapi/internal/nativeupdate"
)

const stateFormat = "github-actions-v2"

func (l *launcher) latest(ctx context.Context) (nativeupdate.Build, error) {
	get := func(path string, out any) string {
		var body bytes.Buffer
		if l.fetch(ctx, "https://api.github.com/repos/"+nativeupdate.Repo+path, "", "application/vnd.github+json", 4<<20, &body) != nil || json.Unmarshal(body.Bytes(), out) != nil {
			return "GitHub metadata unavailable"
		}
		return ""
	}
	var branch struct {
		Name   string
		Commit struct{ SHA string }
	}
	if get("/branches/main", &branch) != "" || branch.Name != "main" {
		return nativeupdate.Build{}, errRelease
	}
	b, reason := nativeupdate.Current(branch.Commit.SHA, get)
	if reason != "" {
		return nativeupdate.Build{}, errors.New(reason)
	}
	if get("/branches/main", &branch) != "" || branch.Name != "main" || branch.Commit.SHA != b.Commit {
		return nativeupdate.Build{}, errRelease
	}
	return b, nil
}

// Install is an explicit first-use operation, never migration. An existing
// installation, trust material, pending transaction or seed is not overwritten.
func (l *launcher) install(ctx context.Context) error {
	return l.installCurrent(ctx, func(ctx context.Context) ([]byte, error) { return l.gh(ctx, "attestation", "trusted-root") })
}

func (l *launcher) installCurrent(ctx context.Context, trust func(context.Context) ([]byte, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	for _, name := range []string{"state.json", ".state.tmp", "seed", "release-key.pem", rootName} {
		if _, err := os.Lstat(filepath.Join(l.base, name)); !os.IsNotExist(err) {
			return errors.New("existing installation or trust material; use a fresh installation directory")
		}
	}
	b, err := l.latest(ctx)
	if err != nil {
		return err
	}
	roots, err := trust(ctx)
	if err != nil || !validRoots(roots) {
		return errors.New("cannot bootstrap official trust roots; check the pinned GitHub CLI and TUF connectivity")
	}
	root := filepath.Join(l.base, rootName)
	if err := durable(root, roots); err != nil {
		return err
	}
	defer func() {
		if l.state.Active == "" {
			_ = os.Remove(root)
		}
	}()
	l.fingerprint = digest(roots)
	a, err := l.candidate(ctx, nativeupdate.Request{Action: "check", Tag: b.Tag(), Commit: b.Commit, RunID: b.ID, Attempt: b.Attempt})
	if err != nil {
		return err
	}
	seed := filepath.Join(l.base, "seed")
	if err := os.Mkdir(seed, 0700); err != nil {
		return err
	}
	defer func() {
		for _, suffix := range []string{"", ".json", ".bundle.json"} {
			_ = os.Remove(filepath.Join(seed, asset+suffix))
		}
		_ = os.Remove(seed)
	}()
	if durable(filepath.Join(seed, asset+".json"), a.raw) != nil || durable(filepath.Join(seed, asset+".bundle.json"), a.sig) != nil {
		return errRelease
	}
	f, err := os.OpenFile(filepath.Join(seed, asset), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0500)
	if err != nil {
		return err
	}
	err = l.downloadBinary(ctx, a, f)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errRelease
	}
	if latest, err := l.latest(ctx); err != nil || latest != b {
		return errors.New("main or build changed while installing; retry")
	}
	return l.load(true)
}
