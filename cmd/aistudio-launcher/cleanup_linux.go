//go:build linux && (amd64 || arm64)

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

// Candidate and Cleanup journal only the exact signed files the supervisor
// has reserved. Never enumerate or recursively delete an installation.
type receipt struct{ Raw, Sig []byte }

func (r release) receipt() *receipt { return &receipt{r.raw, r.sig} }

func (l *launcher) discard(rollback bool) error {
	s := l.state
	if s.Candidate == nil {
		return errLayout
	}
	s.Cleanup, s.Candidate = s.Candidate, nil
	s.Switching = false
	if rollback {
		s.Outcome = "rolled_back"
	}
	if err := l.save(s); err != nil {
		// Keep a warning/blocking marker, but leave Active on the previous
		// revision. The durable candidate journal will be replayed on restart.
		l.state = s
		fmt.Fprintln(os.Stderr, "launcher: rollback cleanup deferred; check disk and restart")
		return nil
	}
	l.retryCleanup()
	return nil
}

func (l *launcher) commit(old release) error {
	s := l.state
	s.Active, s.Outcome, s.Cleanup = l.current.Tag, "updated", old.receipt()
	s.Candidate, s.Switching = nil, false
	// Retire the old release only after this journal is durable and the
	// gateway has been admitted. Slow cleanup must not hold up initial traffic.
	return l.save(s)
}

func (l *launcher) retryCleanup() {
	if l.state.Cleanup == nil {
		return
	}
	if err := l.cleanup(); err != nil {
		fmt.Fprintln(os.Stderr, "launcher: release cleanup incomplete; will retry on restart")
	}
}

func (l *launcher) cleanup() error {
	s := l.state
	r, err := l.signed(s.Cleanup.Raw, s.Cleanup.Sig)
	if err != nil || r.Tag == s.Active {
		return errLayout
	}
	// A restart can see a renamed state file whose directory sync failed.
	// Do not retire the old slot until the new Active is durable.
	if err := syncPath(l.base); err != nil {
		return err
	}
	names := []string{r.Tag}
	if serial(r.Tag) > serial(s.Active) {
		// Staging paths are reserved only for candidates, never for old versions.
		names = append(names, ".stage-"+r.Tag)
	}
	for _, name := range names {
		dir := filepath.Join(l.base, name)
		if err := owned(dir, true); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		for _, suffix := range []string{"", ".bundle.json", ".json"} {
			path := filepath.Join(dir, asset+suffix)
			if err := owned(path, false); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			// A partially downloaded candidate can exist only in the reserved
			// staging directory. A published slot must still match the signed bytes.
			if name == r.Tag {
				if suffix == "" {
					if verifyExecutable(path, r.manifest) != nil {
						return errLayout
					}
				} else {
					want := r.raw
					if suffix == ".bundle.json" {
						want = r.sig
					}
					b, err := readPrivate(path, maxBundle)
					if err != nil || !bytes.Equal(b, want) {
						return errLayout
					}
				}
			}
			if err := os.Remove(path); err != nil {
				return err
			}
		}
		if err := os.Remove(dir); err != nil {
			return err
		}
	}
	if err := syncPath(l.base); err != nil {
		return err
	}
	s.Cleanup = nil
	return l.save(s)
}
