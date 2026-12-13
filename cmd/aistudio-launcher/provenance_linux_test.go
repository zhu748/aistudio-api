//go:build amd64 || arm64

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifiedGitHubPolicy(t *testing.T) {
	raw := []byte("fixture manifest")
	m := manifest{Digest: strings.Repeat("a", 64), RunID: 81, Attempt: 3}
	report := fmt.Sprintf(`[{"verificationResult":{"signature":{"certificate":{
  "buildTrigger":"push","sourceRepositoryVisibilityAtSigning":"public",
  "sourceRepositoryIdentifier":"1486114678","sourceRepositoryOwnerIdentifier":"212748551",
  "runInvocationURI":"https://github.com/zhu748/aistudio-api/actions/runs/81/attempts/3"}},
 "statement":{"subject":[{"name":"%s","digest":{"sha256":"%s"}},{"name":"%s.json","digest":{"sha256":"%s"}}]}}}]`, asset, m.Digest, asset, digest(raw))
	must(t, checkVerified(m, raw, []byte(report)))
	for _, bad := range []string{"push", "public", "1486114678", "212748551", "runs/81", "attempts/3", asset, m.Digest, digest(raw)} {
		if checkVerified(m, raw, []byte(strings.Replace(report, bad, "mismatch", 1))) == nil {
			t.Errorf("accepted %s mismatch", bad)
		}
	}
}

func TestUntrustedVerifierNeverRuns(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "gh")
	must(t, os.WriteFile(path, []byte("not the official CLI"), 0700))
	l := &launcher{base: base}
	if _, err := l.gh(t.Context(), "attestation", "trusted-root"); err == nil {
		t.Fatal("untrusted CLI")
	}
	if validRoots([]byte("null")) || validRoots([]byte("not-root")) {
		t.Fatal("bad root response")
	}
}
