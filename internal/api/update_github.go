package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"aistudioapi/internal/nativeupdate"
)

const (
	githubAPI         = "https://api.github.com/repos/" + upstreamRepo
	githubRateLimit   = "GitHub 请求受限，请稍后重试或配置只读令牌。"
	githubUnavailable = "GitHub 暂不可用或响应无效，请稍后检查。"
	noVerifiedRun     = "该提交尚未通过 main 推送的 Docker 构建与发布核验。"
)

type metadataCache struct {
	etag   string
	value  string
	assets int
}

func readUpdateJSON(body io.Reader, out any) bool {
	const maxBytes = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	return err == nil && len(raw) <= maxBytes && json.Unmarshal(raw, out) == nil
}

// Do not use the gateway transport: no account headers, model proxy,
// upstream dumps, redirect following or arbitrary destinations.
func (m *updateManager) github(ctx context.Context, path string, out any, cache *metadataCache) (int, string) {
	if time.Now().Before(m.githubRetry) {
		return 429, githubRateLimit
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+path, nil)
	if err != nil {
		return 0, githubUnavailable
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	req.Header.Set("User-Agent", "aistudio-api-update-check")
	if cache != nil && cache.etag != "" {
		req.Header.Set("If-None-Match", cache.etag)
	}
	if m.token.value != "" {
		req.Header.Set("Authorization", "Bearer "+m.token.value)
	}
	res, err := m.client.Do(req)
	if err != nil {
		return 0, "GitHub API: " + nativeupdate.ConnectionError(err).Error()
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 200:
		if !readUpdateJSON(res.Body, out) {
			return 0, "GitHub API: " + nativeupdate.Metadata.Error()
		}
		if cache != nil {
			*cache = metadataCache{etag: res.Header.Get("ETag")}
		}
		return 200, ""
	case 304:
		if cache != nil && cache.value != "" && cache.etag != "" {
			return 304, ""
		}
		return 0, githubUnavailable
	case 401:
		return 401, "GitHub 令牌无效或已过期。"
	case 403, 429:
		if res.StatusCode == 429 || res.Header.Get("X-RateLimit-Remaining") == "0" || res.Header.Get("Retry-After") != "" {
			m.githubRetry = time.Now().Add(time.Minute)
			if retry, err := strconv.ParseInt(res.Header.Get("Retry-After"), 10, 32); err == nil && retry > 60 {
				m.githubRetry = time.Now().Add(time.Duration(retry) * time.Second)
			}
			if reset, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && res.Header.Get("X-RateLimit-Remaining") == "0" && reset > m.githubRetry.Unix() {
				m.githubRetry = time.Unix(reset, 0)
			}
			return res.StatusCode, githubRateLimit
		}
		return 403, "GitHub 拒绝访问，请检查只读权限或稍后重试。"
	case 404:
		return 404, "未找到 GitHub 资源，请核对仓库和权限。"
	}
	return res.StatusCode, githubUnavailable
}

func (m *updateManager) mainHead(ctx context.Context) (string, string) {
	var b struct {
		Name   string
		Commit struct{ SHA string }
	}
	code, reason := m.github(ctx, "/branches/main", &b, &m.branch)
	if reason != "" {
		return "", reason
	}
	if code == 200 {
		if b.Name != "main" || !fullSHA.MatchString(b.Commit.SHA) {
			m.branch = metadataCache{}
			return "", "GitHub API: " + nativeupdate.Metadata.Error()
		}
		m.branch.value = b.Commit.SHA
	}
	return m.branch.value, ""
}

var releaseTag = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,119}$`)

func (m *updateManager) latestRelease(ctx context.Context, c *updateCheck) {
	var release struct {
		Tag               string `json:"tag_name"`
		Draft, Prerelease bool
		Assets            []struct{}
	}
	code, reason := m.github(ctx, "/releases/latest", &release, &m.release)
	switch code {
	case 404:
		m.release = metadataCache{}
		c.ReleaseError = "未找到公开正式版"
		return
	case 200:
		if release.Draft || release.Prerelease || !releaseTag.MatchString(release.Tag) ||
			(m.token.value != "" && strings.Contains(release.Tag, m.token.value)) {
			m.release = metadataCache{}
			c.ReleaseError = githubUnavailable
			return
		}
		m.release.value = release.Tag
		m.release.assets = len(release.Assets)
	case 304:
	default:
		c.ReleaseError = reason
		return
	}
	c.Release = m.release.value
	c.Assets = m.release.assets
}

type runRepository struct {
	Name string `json:"full_name"`
}

func (m *updateManager) verifyForward(ctx context.Context, head string) string {
	var comparison struct {
		Status string
		Ahead  int                  `json:"ahead_by"`
		Behind int                  `json:"behind_by"`
		Base   struct{ SHA string } `json:"merge_base_commit"`
	}
	if _, reason := m.github(ctx, "/compare/"+m.info.Commit+"..."+head+"?per_page=1", &comparison, nil); reason != "" {
		return reason
	}
	if comparison.Status == "behind" {
		return "当前版本领先于目标，不允许自动降级。"
	}
	if comparison.Status != "ahead" || comparison.Ahead < 1 || comparison.Behind != 0 || comparison.Base.SHA != m.info.Commit {
		return "当前版本不是目标提交的祖先，不能自动降级或切换分支。"
	}
	return ""
}

// Branch membership and CI status are deployment policy, not executable
// signatures. Render builds directly from the accepted Git object ID.
func (m *updateManager) verifiedRun(ctx context.Context, c *updateCheck) (int64, string) {
	head := c.Head
	if reason := m.verifyForward(ctx, head); reason != "" {
		return 0, reason
	}
	var result struct {
		Runs []struct {
			ID                              int64
			Attempt                         int64  `json:"run_attempt"`
			Branch                          string `json:"head_branch"`
			SHA                             string `json:"head_sha"`
			Repository                      runRepository
			HeadRepo                        runRepository `json:"head_repository"`
			Status, Conclusion, Path, Event string
		} `json:"workflow_runs"`
	}
	if _, reason := m.github(ctx, "/actions/workflows/docker-image.yml/runs?branch=main&event=push&per_page=1&head_sha="+head, &result, nil); reason != "" {
		return 0, reason
	}
	if len(result.Runs) != 1 {
		return 0, noVerifiedRun
	}
	run := result.Runs[0]
	const workflow = ".github/workflows/docker-image.yml"
	if run.ID <= 0 || run.Attempt < 1 || (run.Path != workflow && run.Path != workflow+"@main" && run.Path != workflow+"@refs/heads/main") ||
		run.SHA != head || run.Branch != "main" || run.Event != "push" || run.Repository.Name != upstreamRepo || run.HeadRepo.Name != upstreamRepo ||
		run.Status != "completed" || run.Conclusion != "success" {
		return 0, noVerifiedRun
	}
	var jobs struct {
		Jobs []struct {
			RunID                    int64  `json:"run_id"`
			SHA                      string `json:"head_sha"`
			Name, Status, Conclusion string
		}
	}
	if _, reason := m.github(ctx, fmt.Sprintf("/actions/runs/%d/attempts/%d/jobs?per_page=100", run.ID, run.Attempt), &jobs, nil); reason != "" {
		return 0, reason
	}
	required := map[string]bool{"Build Linux amd64": true, "Build Linux arm64": true, "Publish Verified Docker Image": true, "Release Quality / Verify Release Commit": true}
	for _, j := range jobs.Jobs {
		if needed, known := required[j.Name]; known {
			if !needed {
				return 0, noVerifiedRun
			}
			if j.RunID != run.ID || j.SHA != head || j.Status != "completed" || j.Conclusion != "success" {
				return 0, noVerifiedRun
			}
			required[j.Name] = false
		}
	}
	for _, missing := range required {
		if missing {
			return 0, noVerifiedRun
		}
	}
	c.runAttempt = run.Attempt
	return run.ID, ""
}
