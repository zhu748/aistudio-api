//go:build linux && (amd64 || arm64)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"time"

	"aistudioapi/internal/nativeupdate"
)

const asset = "aistudio-api-linux-" + runtime.GOARCH
const maxBinary = 96 << 20

var tagFormat = regexp.MustCompile(`^v[1-9][0-9]{0,11}$`)
var shaFormat = regexp.MustCompile(`^[a-f0-9]{40}$`)
var digestFormat = regexp.MustCompile(`^[a-f0-9]{64}$`)
var errRelease = errors.New("invalid signed native release")

type manifest struct {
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
	n, _ := strconv.ParseInt(tag[1:], 10, 64)
	return n
}

func signed(key ed25519.PublicKey, raw, sig []byte) (release, error) {
	var m manifest
	if len(key) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize || len(raw) > 4096 ||
		!ed25519.Verify(key, raw, sig) || json.Unmarshal(raw, &m) != nil ||
		m.Schema != 1 || m.DataSchema != 1 || m.Repo != nativeupdate.Repo || serial(m.Tag) == 0 ||
		m.OS != runtime.GOOS || m.Arch != runtime.GOARCH || !shaFormat.MatchString(m.Commit) ||
		!digestFormat.MatchString(m.Digest) || m.Size <= 0 || m.Size > maxBinary {
		return release{}, errRelease
	}
	return release{m, raw, sig}, nil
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
	sig, err := readPrivate(filepath.Join(dir, asset+".json.sig"), ed25519.SignatureSize)
	if err != nil {
		return release{}, err
	}
	rel, err := signed(l.key, raw, sig)
	if err != nil {
		return release{}, err
	}
	return rel, verifyExecutable(filepath.Join(dir, asset), rel.manifest)
}

func releaseClient() *http.Client {
	return &http.Client{
		Timeout:   55 * time.Second,
		Transport: &http.Transport{DisableCompression: true, MaxResponseHeaderBytes: 64 << 10, IdleConnTimeout: 15 * time.Second},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			// Public assets only. No API token, cookies, environment proxy, mirrors
			// or response-provided download URLs. Permit just GitHub's asset CDN.
			if len(via) != 1 || r.URL.Scheme != "https" || r.URL.Host != "release-assets.githubusercontent.com" || r.URL.User != nil {
				return http.ErrUseLastResponse
			}
			r.Header.Del("Referer")
			return nil
		},
	}
}

func (l *launcher) download(ctx context.Context, tag, suffix string, limit int64, w io.Writer) error {
	if serial(tag) == 0 || (suffix != "" && suffix != ".json" && suffix != ".json.sig") {
		return errRelease
	}
	address := "https://github.com/" + nativeupdate.Repo + "/releases/download/" + tag + "/" + asset + suffix
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return errRelease
	}
	res, err := l.client.Do(req)
	if err != nil {
		return errRelease
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.ContentLength > limit {
		return errRelease
	}
	n, err := io.Copy(w, io.LimitReader(res.Body, limit+1))
	if err != nil || n > limit {
		return errRelease
	}
	return nil
}

func (l *launcher) candidate(ctx context.Context, tag string) (release, error) {
	if serial(tag) <= l.state.High || l.state.Cleanup != nil || l.state.Candidate != nil {
		return release{}, errRelease
	}
	raw, sig := new(bytes.Buffer), new(bytes.Buffer)
	if l.download(ctx, tag, ".json", 4096, raw) != nil || l.download(ctx, tag, ".json.sig", 64, sig) != nil {
		return release{}, errRelease
	}
	r, err := signed(l.key, raw.Bytes(), sig.Bytes())
	if err != nil || r.Tag != tag || r.Commit == l.current.Commit {
		return release{}, errRelease
	}
	return r, nil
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
	if err := durable(filepath.Join(tmp, asset+".json.sig"), r.sig); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(tmp, asset), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0500)
	if err != nil {
		return err
	}
	if err = copyBinary(f); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errRelease
	}
	if _, err = l.local(tmp); err != nil {
		return err
	}
	if syncPath(tmp) != nil || os.Rename(tmp, final) != nil {
		return fmt.Errorf("unable to publish %s", r.Tag)
	}
	return syncPath(l.base)
}
