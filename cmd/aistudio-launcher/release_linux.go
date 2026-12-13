//go:build linux && (amd64 || arm64)

package main

import (
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"

	"aistudioapi/internal/nativeupdate"
)

const asset = "aistudio-api-linux-" + runtime.GOARCH
const maxBinary = 96 << 20

var tagFormat = regexp.MustCompile(`^build-[1-9][0-9]{0,11}$`)

var digestFormat = regexp.MustCompile(`^[a-f0-9]{64}$`)

const errRelease = nativeupdate.Verification

type manifest struct {
	RunID      int64  `json:"run_id"`
	Attempt    int64  `json:"run_attempt"`
	Schema     int    `json:"schema"`
	DataSchema int    `json:"data_schema"`
	Repo       string `json:"repo"`
	Tag        string `json:"tag"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	Commit     string `json:"commit"`
	Digest     string `json:"sha256"`
	Size       int64  `json:"size"`
}

type release struct {
	manifest
	raw, sig []byte
}

func serial(tag string) int64 {
	if !tagFormat.MatchString(tag) {
		return 0
	}
	n, _ := strconv.ParseInt(tag[6:], 10, 64)
	return n
}

func verifyExecutable(path string, m manifest) error {
	if err := owned(path, false); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, m.Size+1)); err != nil || n != m.Size || hex.EncodeToString(h.Sum(nil)) != m.Digest {
		return errRelease
	}
	info, err := buildinfo.Read(f)
	if err != nil || info.Path != "aistudioapi/cmd/aistudio-api" || info.Main.Path != "aistudioapi" {
		return errRelease
	}
	attrs := map[string]string{}
	for _, v := range info.Settings {
		attrs[v.Key] = v.Value
	}
	if attrs["GOARCH"] != m.Arch || attrs["GOOS"] != m.OS || attrs["CGO_ENABLED"] != "0" ||
		attrs["-tags"] != "aistudio_native" || attrs["vcs"] != "git" || attrs["vcs.modified"] != "false" || attrs["vcs.revision"] != m.Commit {
		return errRelease
	}
	return nil
}

func (l *launcher) local(dir string) (release, error) {
	if err := owned(dir, true); err != nil {
		return release{}, err
	}
	raw, err := readPrivate(filepath.Join(dir, asset+".json"), 4096)
	if err != nil {
		return release{}, err
	}
	sig, err := readPrivate(filepath.Join(dir, asset+".bundle.json"), maxBundle)
	if err != nil {
		return release{}, err
	}
	rel, err := l.signed(raw, sig)
	if err != nil {
		return release{}, err
	}
	return rel, verifyExecutable(filepath.Join(dir, asset), rel.manifest)
}

// No archives, extraction paths or hooks. Publish a complete immutable slot
// only after checking its exact bytes and build identity. Never edit a slot.
func (l *launcher) stage(r release, copyBinary func(io.Writer) error) error {
	final := filepath.Join(l.base, r.Tag)
	tmp := filepath.Join(l.base, ".stage-"+r.Tag)
	for _, path := range []string{tmp, final} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return errRelease
		}
	}
	s := l.state
	s.Candidate = r.receipt()
	if err := l.save(s); err != nil {
		return err
	}
	if err := os.Mkdir(tmp, 0700); err != nil {
		return err
	}
	if err := durable(filepath.Join(tmp, asset+".json"), r.raw); err != nil {
		return err
	}
	if err := durable(filepath.Join(tmp, asset+".bundle.json"), r.sig); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(tmp, asset), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0500)
	if err != nil {
		return err
	}
	if err = copyBinary(f); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return nativeupdate.Storage
	}
	if _, err = l.local(tmp); err != nil {
		return err
	}
	if syncPath(tmp) != nil || os.Rename(tmp, final) != nil {
		return fmt.Errorf("unable to publish %s", r.Tag)
	}
	return syncPath(l.base)
}
