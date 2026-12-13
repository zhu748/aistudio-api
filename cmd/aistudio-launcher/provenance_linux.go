//go:build linux && (amd64 || arm64)

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"aistudioapi/internal/nativeupdate"
)

const rootName = "trusted-root.jsonl"
const maxBundle = 128 << 10
const projectURL = "https://github.com/" + nativeupdate.Repo
const identity = projectURL + "/" + nativeupdate.Workflow + "@refs/heads/main"

// SHA-256 of the executable inside GitHub CLI 2.107.0's official Linux
// archives, not the archives themselves. No PATH, shell, login, plugin,
// repository config, application secret or update-provided command is used.
func (l *launcher) gh(ctx context.Context, args ...string) ([]byte, error) {
	path := filepath.Join(l.base, "gh")
	if owned(path, false) != nil {
		return nil, errLayout
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	want := "65e098a13a11574c11336202c5fb2bf7dea32988af63786a9f70ce9e12ac7514"
	if runtime.GOARCH == "arm64" {
		want = "5570224fa0dd3c12f2a4cd32118d5321674f4418c618c2438881a1154bf7bcb4"
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, 128<<20)); err != nil || hex.EncodeToString(h.Sum(nil)) != want {
		return nil, errors.New("GitHub CLI 2.107.0 executable digest mismatch")
	}
	// Run the same inode we just hashed. A dedicated private HOME also
	// prevents gh from consulting the service account's normal credentials.
	dir := filepath.Join(l.base, ".gh-verifier")
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	if owned(dir, true) != nil {
		return nil, errLayout
	}
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3", args...)
	cmd.ExtraFiles = []*os.File{f}
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "GH_CONFIG_DIR=" + dir, "GH_NO_UPDATE_NOTIFIER=1", "GH_PROMPT_DISABLED=1", "GH_NO_EXTENSION_UPDATE_NOTIFIER=1"}
	var data []byte
	if len(args) == 2 && args[0] == "attestation" && args[1] == "trusted-root" {
		proxy, err := nativeupdate.ProxyURL()
		if err != nil {
			return nil, err
		}
		data, err = bootstrap(ctx, cmd, proxy)
		if err != nil {
			return nil, bootstrapError(err)
		}
	} else {
		data, err = cmd.Output()
		if err != nil {
			return nil, errRelease
		}
	}
	if len(data) == 0 || len(data) > 1<<20 {
		return nil, nativeupdate.Metadata
	}
	return data, nil
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// Verify against GitHub CLI's authenticated TUF roots, acquired on first
// install, never against a root fetched alongside the executable or bundle.
func (l *launcher) verifyBundle(m manifest, raw, bundle []byte) error {
	roots := filepath.Join(l.base, rootName)
	data, err := readPrivate(roots, 1<<20)
	if err != nil || l.fingerprint == "" || digest(data) != l.fingerprint {
		return errRelease
	}
	dir, err := os.MkdirTemp(l.base, ".verify-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	file := filepath.Join(dir, asset+".json")
	proof := filepath.Join(dir, asset+".bundle.json")
	defer os.Remove(file)
	defer os.Remove(proof)
	if durable(file, raw) != nil || durable(proof, bundle) != nil {
		return errRelease
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	out, err := l.gh(ctx, "attestation", "verify", file, "--bundle", proof, "--custom-trusted-root", roots,
		"--repo", nativeupdate.Repo, "--cert-identity", identity, "--cert-oidc-issuer", "https://token.actions.githubusercontent.com",
		"--source-ref", "refs/heads/main", "--source-digest", m.Commit, "--signer-digest", m.Commit,
		"--deny-self-hosted-runners", "--predicate-type", "https://slsa.dev/provenance/v1", "--format", "json")
	if err != nil {
		return errRelease
	}
	return checkVerified(m, raw, out)
}

// Enforce additional policy only on verified results, not an unsigned copy
// of the statement. The same attestation must name both exact digests.
func checkVerified(m manifest, raw, out []byte) error {
	var results []struct {
		VerificationResult struct {
			Signature struct {
				Certificate struct {
					BuildTrigger, RunInvocationURI, SourceRepositoryIdentifier, SourceRepositoryOwnerIdentifier, SourceRepositoryVisibilityAtSigning string
				}
			}
			Statement struct {
				Subject []struct {
					Name   string
					Digest struct{ SHA256 string }
				}
			}
		}
	}
	if json.Unmarshal(out, &results) != nil || len(results) != 1 {
		return errRelease
	}
	v := results[0].VerificationResult
	cert := v.Signature.Certificate
	if cert.BuildTrigger != "push" || cert.SourceRepositoryVisibilityAtSigning != "public" ||
		cert.SourceRepositoryIdentifier != strconv.FormatInt(nativeupdate.RepoID, 10) ||
		cert.SourceRepositoryOwnerIdentifier != strconv.FormatInt(nativeupdate.OwnerID, 10) ||
		cert.RunInvocationURI != fmt.Sprintf("%s/actions/runs/%d/attempts/%d", projectURL, m.RunID, m.Attempt) {
		return errRelease
	}
	expected := map[string]string{asset: m.Digest, asset + ".json": digest(raw)}
	for _, sub := range v.Statement.Subject {
		if want, ok := expected[sub.Name]; !ok || sub.Digest.SHA256 != want {
			return errRelease
		}
		delete(expected, sub.Name)
	}
	if len(expected) != 0 {
		return errRelease
	}
	return nil
}

func (l *launcher) signed(raw, bundle []byte) (release, error) {
	var m manifest
	if len(raw) > 4096 || len(bundle) == 0 || len(bundle) > maxBundle || json.Unmarshal(raw, &m) != nil ||
		m.Schema != 2 || m.DataSchema != 1 || m.Repo != nativeupdate.Repo || serial(m.Tag) == 0 || m.RunID <= 0 || m.Attempt <= 0 ||
		m.OS != runtime.GOOS || m.Arch != runtime.GOARCH || !nativeupdate.FullSHA.MatchString(m.Commit) ||
		!digestFormat.MatchString(m.Digest) || m.Size <= 0 || m.Size > maxBinary {
		return release{}, errRelease
	}
	verify := l.verifyBundle
	if l.verifier != nil {
		verify = l.verifier
	}
	if verify(m, raw, bundle) != nil {
		return release{}, errRelease
	}
	return release{m, raw, bundle}, nil
}

// Reject a malformed trust root response before persisting anything.
func validRoots(b []byte) bool {
	lines := bytes.Split(bytes.TrimSpace(b), []byte{'\n'})
	if len(lines) == 0 {
		return false
	}
	for _, line := range lines {
		var root struct{ MediaType string }
		if json.Unmarshal(line, &root) != nil || root.MediaType == "" {
			return false
		}
	}
	return true
}
