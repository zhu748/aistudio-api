//go:build linux && (amd64 || arm64)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"aistudioapi/internal/nativeupdate"
)

const stateFormat = "github-actions-v2"

func (l *launcher) latest(ctx context.Context) (nativeupdate.Build, error) {
	get := func(path string, out any) string {
		var body bytes.Buffer
		if err := l.fetch(ctx, "https://api.github.com/repos/"+nativeupdate.Repo+path, "", "application/vnd.github+json", 4<<20, &body); err != nil {
			return "GitHub API: " + err.Error()
		}
		if json.Unmarshal(body.Bytes(), out) != nil {
			return "GitHub API: " + nativeupdate.Metadata.Error()
		}
		return ""
	}
	mainHead := func() (string, error) {
		var branch struct {
			Name   string
			Commit struct{ SHA string }
		}
		if reason := get("/branches/main", &branch); reason != "" {
			return "", errors.New(reason)
		}
		if branch.Name != "main" || !nativeupdate.FullSHA.MatchString(branch.Commit.SHA) {
			return "", fmt.Errorf("GitHub main: %w", nativeupdate.Metadata)
		}
		return branch.Commit.SHA, nil
	}
	head, err := mainHead()
	if err != nil {
		return nativeupdate.Build{}, err
	}
	b, reason := nativeupdate.Current(head, get)
	if reason != "" {
		return nativeupdate.Build{}, errors.New(reason)
	}
	if head, err := mainHead(); err != nil {
		return nativeupdate.Build{}, err
	} else if head != b.Commit {
		return nativeupdate.Build{}, errors.New("main changed while checking the build; retry")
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
	if err != nil {
		return fmt.Errorf("TUF: %w", err)
	}
	if !validRoots(roots) {
		return fmt.Errorf("TUF: %w", nativeupdate.Metadata)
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
		return fmt.Errorf("GHCR: %w", err)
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
		return nativeupdate.Storage
	}
	f, err := os.OpenFile(filepath.Join(seed, asset), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0500)
	if err != nil {
		return err
	}
	err = l.downloadBinary(ctx, a, f)
	if closeErr := f.Close(); err != nil {
		return fmt.Errorf("GHCR: %w", err)
	} else if closeErr != nil {
		return nativeupdate.Storage
	}
	if latest, err := l.latest(ctx); err != nil {
		return err
	} else if latest != b {
		return errors.New("main or build changed while installing; retry")
	}
	return l.load(true)
}
