//go:build linux && (amd64 || arm64)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"aistudioapi/internal/nativeupdate"
)

const registry = "https://ghcr.io/v2/" + nativeupdate.Repo + "/"
const anonymous = "https://ghcr.io/token?scope=repository%3Azhu748%2Faistudio-api%3Apull&service=ghcr.io"
const manifestMedia = "application/vnd.oci.image.manifest.v1+json"
const nativeMedia = "application/vnd.aistudio.gateway.v2"
const bundleMedia = "application/vnd.dev.sigstore.bundle.v0.3+json"

func releaseClient() *http.Client {
	tr := &http.Transport{DisableCompression: true, MaxResponseHeaderBytes: 64 << 10, IdleConnTimeout: 15 * time.Second}
	nativeupdate.ConfigureNetwork(tr, true)
	return &http.Client{
		Timeout:   55 * time.Second,
		Transport: tr,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) != 1 || !strings.HasPrefix(via[0].URL.String(), registry+"blobs/sha256:") || r.URL.Scheme != "https" ||
				r.URL.Host != "pkg-containers.githubusercontent.com" || r.URL.User != nil {
				return http.ErrUseLastResponse
			}
			r.Header.Del("Authorization")
			r.Header.Del("Referer")
			return nil
		},
	}
}

func (l *launcher) fetch(ctx context.Context, address, token, accept string, limit int64, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return errRelease
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", accept)
	res, err := l.client.Do(req)
	if err != nil {
		return nativeupdate.ConnectionError(err)
	}
	defer res.Body.Close()
	if res.StatusCode == 429 || res.StatusCode == 403 && (res.Header.Get("X-RateLimit-Remaining") == "0" || res.Header.Get("Retry-After") != "") {
		return nativeupdate.RateLimit
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("%w (HTTP %d)", nativeupdate.HTTP, res.StatusCode)
	}
	if res.ContentLength > limit {
		return nativeupdate.Metadata
	}
	n, err := io.Copy(w, io.LimitReader(res.Body, limit+1))
	if err != nil {
		var local *os.PathError
		if errors.As(err, &local) {
			return nativeupdate.Storage
		}
		return nativeupdate.ConnectionError(err)
	}
	if n > limit {
		return nativeupdate.Metadata
	}
	return nil
}

type layer struct {
	MediaType, Digest string
	Size              int64
	Annotations       map[string]string
}

func (l *launcher) blob(ctx context.Context, token string, d layer) ([]byte, error) {
	var buf bytes.Buffer
	if err := l.fetch(ctx, registry+"blobs/"+d.Digest, token, "application/octet-stream", d.Size, &buf); err != nil {
		return nil, err
	}
	if int64(buf.Len()) != d.Size || "sha256:"+digest(buf.Bytes()) != d.Digest {
		return nil, errRelease
	}
	return buf.Bytes(), nil
}

type artifact struct {
	release
	token, ociDigest string
}

// GHCR is a transport, never the trust root. Resolve the native tag only
// during check; a confirmation and every blob request use immutable digests.
func (l *launcher) candidate(ctx context.Context, q nativeupdate.Request) (artifact, error) {
	tagSerial := serial(q.Tag)
	if (q.Action != "check" && q.Action != "prepare") || tagSerial == 0 || q.RunID <= 0 || q.Attempt <= 0 ||
		!nativeupdate.FullSHA.MatchString(q.Commit) || q.Commit == l.current.Commit {
		return artifact{}, errRelease
	}
	if l.state.Cleanup != nil || l.state.Candidate != nil {
		return artifact{}, nativeupdate.UpdateBusy
	}
	if tagSerial <= l.state.High {
		return artifact{}, nativeupdate.AlreadyTried
	}
	ref := fmt.Sprintf("native-%s-%d-%d-%s", q.Commit, q.RunID, q.Attempt, runtime.GOARCH)
	if q.Action == "prepare" {
		if !digestFormat.MatchString(q.Digest) {
			return artifact{}, errRelease
		}
		ref = "sha256:" + q.Digest
	}
	var token struct{ Token string }
	var buf bytes.Buffer
	if err := l.fetch(ctx, anonymous, "", "application/json", 16384, &buf); err != nil {
		return artifact{}, err
	}
	if json.Unmarshal(buf.Bytes(), &token) != nil || token.Token == "" {
		return artifact{}, nativeupdate.Metadata
	}
	buf.Reset()
	if err := l.fetch(ctx, registry+"manifests/"+ref, token.Token, manifestMedia, 64<<10, &buf); err != nil {
		return artifact{}, err
	}
	ociDigest := digest(buf.Bytes())
	if q.Action == "prepare" && ociDigest != q.Digest {
		return artifact{}, errRelease
	}
	var index struct {
		SchemaVersion           int
		MediaType, ArtifactType string
		Layers                  []layer
	}
	if json.Unmarshal(buf.Bytes(), &index) != nil || index.SchemaVersion != 2 || index.MediaType != manifestMedia || index.ArtifactType != nativeMedia || len(index.Layers) != 3 {
		return artifact{}, nativeupdate.Metadata
	}
	available := map[string]layer{}
	expected := map[string]struct {
		media string
		limit int64
	}{
		asset: {"application/octet-stream", maxBinary}, asset + ".json": {"application/json", 4096}, asset + ".bundle.json": {bundleMedia, maxBundle},
	}
	for _, d := range index.Layers {
		name := d.Annotations["org.opencontainers.image.title"]
		need, ok := expected[name]
		if !ok || d.MediaType != need.media || d.Size <= 0 || d.Size > need.limit || !strings.HasPrefix(d.Digest, "sha256:") || !digestFormat.MatchString(d.Digest[7:]) {
			return artifact{}, errRelease
		}
		available[name] = d
		delete(expected, name)
	}
	raw, err := l.blob(ctx, token.Token, available[asset+".json"])
	if err != nil {
		return artifact{}, err
	}
	proof, err := l.blob(ctx, token.Token, available[asset+".bundle.json"])
	if err != nil {
		return artifact{}, err
	}
	r, err := l.signed(raw, proof)
	if err != nil || r.Tag != q.Tag || r.Commit != q.Commit || r.RunID != q.RunID || r.Attempt != q.Attempt ||
		r.Size != available[asset].Size || "sha256:"+r.Digest != available[asset].Digest {
		return artifact{}, errRelease
	}
	return artifact{r, token.Token, ociDigest}, nil
}

func (l *launcher) downloadBinary(ctx context.Context, a artifact, w io.Writer) error {
	return l.fetch(ctx, registry+"blobs/sha256:"+a.Digest, a.token, "application/octet-stream", a.Size, w)
}
