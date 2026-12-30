package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aistudioapi/internal/nativeupdate"
	"aistudioapi/internal/wire"
)

const upstreamRepo = nativeupdate.Repo

var fullSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)

type installedBuild struct {
	Mode     string `json:"mode"`
	Source   string `json:"source"`
	Platform string `json:"platform"`
	Commit   string `json:"commit"`
	Modified bool   `json:"modified"`
}

// imageCommit is set at link time by the official image build, not by runtime
// environment variables. It identifies the source revision, not a signature.
var imageCommit string

// Never infer a running commit from the remote branch, a mutable tag, or
// whatever happens to be checked out on disk after the binary was started.
func currentBuild() installedBuild {
	info, _ := debug.ReadBuildInfo()
	return identifyBuild(info, imageCommit)
}

func identifyBuild(info *debug.BuildInfo, baked string) installedBuild {
	b := installedBuild{Mode: "standalone", Platform: runtime.GOOS + "/" + runtime.GOARCH, Source: "unknown"}
	if os.Getenv("AISTUDIO_DISTRIBUTION") == "docker" || baked != "" {
		b.Mode = "docker"
	}
	// Prefer a matching platform SHA over image over VCS, but never resolve
	// contradictory build evidence by falling back to an operator declaration.
	record := func(source, sha string) {
		if sha == "" || b.Source == "conflict" {
			return
		}
		if !fullSHA.MatchString(sha) || (b.Commit != "" && b.Commit != sha) {
			b.Source, b.Commit = "conflict", ""
			return
		}
		b.Source, b.Commit = source, sha
	}
	if info != nil {
		for _, v := range info.Settings {
			switch v.Key {
			case "vcs.revision":
				record("vcs", v.Value)
			case "vcs.modified":
				b.Modified = v.Value == "true"
			}
		}
	}
	record("image", baked)
	if os.Getenv("RENDER") == "true" {
		b.Mode = "render"
		record("render", os.Getenv("RENDER_GIT_COMMIT"))
	} else if sha := os.Getenv("AISTUDIO_IMAGE_REVISION"); b.Mode == "docker" && b.Source == "unknown" && fullSHA.MatchString(sha) {
		b.Source, b.Commit = "declared", sha
	}
	return b
}

type updateInfo struct {
	installedBuild
	Native      *nativeupdate.Reply `json:"native,omitempty"`
	TokenSource string              `json:"token_source"`
	TokenSet    bool                `json:"token_set"`
	Revision    string              `json:"revision"`
	Check       *updateCheck        `json:"check,omitempty"`
	Pending     *deployReceipt      `json:"pending,omitempty"`
}

type updateCheck struct {
	Native       *nativeCandidate `json:"native,omitempty"`
	Head         string           `json:"head"`
	Release      string           `json:"release"`
	Assets       int              `json:"assets"`
	ReleaseError string           `json:"release_error,omitempty"`
	CheckedAt    time.Time        `json:"checked_at"`
	Reason       string           `json:"reason"`
	RunID        int64            `json:"run_id,omitempty"`
	Confirmation string           `json:"confirmation,omitempty"`
	liveID       string
	runAttempt   int64
}

type updateManager struct {
	mu                             sync.Mutex
	client                         http.Client
	info                           updateInfo
	lastFailure                    *deployReceipt
	token                          githubCredential
	branch, release                metadataCache
	githubRetry                    time.Time
	renderKey, serviceID, hostname string
}

func newUpdateManager(dir, secrets string, managedNative bool) *updateManager {
	tr := &http.Transport{MaxResponseHeaderBytes: 64 << 10, IdleConnTimeout: 30 * time.Second}
	if managedNative {
		nativeupdate.ConfigureNetwork(tr, false)
	}
	m := &updateManager{
		client: http.Client{
			Timeout:       6 * time.Second,
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		info: updateInfo{installedBuild: currentBuild(), Revision: randomHex(16)},
	}
	m.token = loadGithubCredential(dir, secrets, m.info.Mode == "render")
	m.info.TokenSource, m.info.TokenSet = m.token.source, m.token.value != ""
	if m.info.Mode == "render" {
		m.serviceID = os.Getenv("AISTUDIO_UPDATE_RENDER_SERVICE_ID")
		m.hostname = os.Getenv("RENDER_EXTERNAL_HOSTNAME")
		if validServiceID.MatchString(m.serviceID) && m.serviceID == os.Getenv("RENDER_SERVICE_ID") {
			m.renderKey, _ = readUpdateSecret(secrets, "aistudio-render-key")
		}
	}
	return m
}

func sameUpdateOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 && r.Method == http.MethodGet {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	u, err := url.Parse(origins[0])
	if err != nil || u.User != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) || origins[0] != u.Scheme+"://"+u.Host {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))
}

func decodeUpdateBody(w http.ResponseWriter, r *http.Request, out any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return false
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || !utf8.Valid(data) || wire.ValidateJSONSurrogates(data, false) != nil {
		return false
	}
	data = bytes.TrimLeft(data, " \t\r\n")
	if len(data) == 0 || data[0] != '{' {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}

func (s *Server) handleUpdates(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(code int, msg string) { s.writeJSON(w, code, map[string]string{"detail": msg}) }
	if !s.isAdminPasswordSession(r) || r.URL.RawQuery != "" || !sameUpdateOrigin(r) {
		fail(403, "请用管理密码登录，从同源 HTTPS 页面或本机操作。")
		return
	}
	s.updateOnce.Do(func() {
		if s.updates == nil {
			s.updates = newUpdateManager(s.Settings.DataDir, "/etc/secrets", s.native != nil)
		}
	})
	m := s.updates
	path := strings.TrimPrefix(r.URL.Path, "/api/updates")
	if (path == "" && r.Method != http.MethodGet) || (path != "" && r.Method != http.MethodPost) {
		fail(405, "请求方法不支持")
		return
	}
	var input struct {
		Revision        string  `json:"revision"`
		Token           *string `json:"token"`
		Target          string  `json:"target"`
		Confirmation    string  `json:"confirmation"`
		AcceptRestart   bool    `json:"accept_restart"`
		AcceptEphemeral bool    `json:"accept_ephemeral"`
	}
	if path != "" && !decodeUpdateBody(w, r, &input) {
		fail(400, "请求格式无效")
		return
	}
	if !m.mu.TryLock() {
		fail(409, "正在进行另一项更新操作，请稍后再试。")
		return
	}
	defer m.mu.Unlock()
	if s.native != nil {
		s.mu.Lock()
		switching := s.updateGuard.submitting
		s.mu.Unlock()
		if switching {
			fail(409, "正在切换版本，请稍后重新登录核实。")
			return
		}
	}
	timeout := 24 * time.Second
	if path == "/check" && s.native != nil {
		timeout = 70 * time.Second
	}
	if path == "/native-apply" {
		timeout = 105 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	stop := context.AfterFunc(s.lifetime, cancel)
	defer stop()
	// A slow upload may have finished after the administrator signed out.
	if path != "" && (!s.isAdminPasswordSession(r) || ctx.Err() != nil || s.lifetime.Err() != nil) {
		fail(403, "会话已失效或请求已取消。")
		return
	}
	switch path {
	case "":
		if c := m.info.Check; c != nil && time.Since(c.CheckedAt) > time.Minute {
			m.info.Check = nil
		}
	case "/token":
		if input.Revision != m.info.Revision {
			fail(409, "配置已变更，请重新读取。")
			return
		}
		if input.Token == nil || !m.token.set(*input.Token) {
			fail(400, "无法修改令牌，请检查格式或部署密钥设置。")
			return
		}
		m.info.Revision = randomHex(16)
		m.info.TokenSet = m.token.value != ""
		m.branch, m.release = metadataCache{}, metadataCache{}
		m.githubRetry = time.Time{}
		m.info.Check = nil
	case "/check":
		if c := m.info.Check; c == nil || time.Since(c.CheckedAt) >= time.Minute {
			m.info.Check = m.check(ctx, s, r, false)
		}
	case "/native-apply":
		m.applyNative(ctx, s, w, r, input.Target, input.Confirmation, input.AcceptRestart)
		return
	case "/apply":
		if m.info.Pending != nil {
			fail(409, "已有待核实的部署，请检查状态。")
			return
		}
		// A network intermediary can return its own 4xx even after acceptance.
		// Only a definitive rejection should clear the UI's provisional receipt.
		reject := func(detail string) {
			s.writeJSON(w, 409, map[string]string{"code": "update_not_submitted", "detail": detail})
		}
		c := m.info.Check
		if !input.AcceptEphemeral || c == nil || c.Confirmation == "" ||
			input.Confirmation != c.Confirmation || input.Target != c.Head ||
			time.Since(c.CheckedAt) > 2*time.Minute {
			reject("确认已失效或目标不匹配，请重新检查版本。")
			return
		}
		// Consume once, even on an ambiguous network error. Re-read both
		// authorities; no client-supplied revision, URL or service becomes a target.
		m.info.Check = nil
		proof := m.check(ctx, s, r, true)
		if proof.Confirmation == "" || proof.Head != c.Head || proof.RunID != c.RunID ||
			proof.runAttempt != c.runAttempt || proof.liveID != c.liveID {
			reject("部署条件已变化或无法复核，未提交。请重新检查版本。")
			return
		}
		result, reason := m.submitIfIdle(ctx, s, r, proof)
		if reason != "" {
			reject(reason)
			return
		}
		m.info.Pending, m.lastFailure = result, nil
		s.writeJSON(w, 202, result)
		return
	case "/status":
		if m.renderEligibility(s, r) != "" {
			fail(409, "当前部署不支持查询 Render 状态。")
			return
		}
		status, reason := m.deploymentStatus(ctx)
		if reason != "" {
			fail(502, reason)
			return
		}
		s.writeJSON(w, 200, status)
		return
	default:
		fail(404, "Not found")
		return
	}
	m.info.Native = m.nativeStatus(s)
	// A cached remote head is still useful, but an offer must not outlive
	// confirmation that the launcher can switch this installation.
	if c := m.info.Check; c != nil && c.Native != nil {
		if reason := nativeBlockReason(m.info.Native); reason != "" {
			c.Native, c.Reason = nil, reason
		}
	}
	s.writeJSON(w, 200, m.info)
}

func (m *updateManager) check(ctx context.Context, s *Server, r *http.Request, apply bool) *updateCheck {
	c := &updateCheck{CheckedAt: time.Now().UTC()}
	managed := !apply && s.native != nil
	c.Head, c.Reason = m.mainHead(ctx)
	if !apply && !managed {
		m.latestRelease(ctx, c)
	}
	if c.Reason != "" {
		return c
	}
	switch {
	case m.info.Pending != nil:
		c.Reason = "已请求部署，请先核实 Render 中的结果。"
	case m.info.Source == "conflict":
		c.Reason = "构建或平台提交信息冲突，无法确认当前版本。"
	case m.info.Modified:
		c.Reason = "当前构建包含本地修改，不能直接替换。"
	case m.info.Commit == "":
		c.Reason = "当前构建没有可识别的提交信息，无法比较。"
	case c.Head == m.info.Commit:
		c.Reason = "当前提交与 main 相同。"
	case managed:
		c.Reason = m.nativeCheck(ctx, s, c)
	default:
		c.Reason = m.renderEligibility(s, r)
		if c.Reason == "" {
			c.RunID, c.Reason = m.verifiedRun(ctx, c)
		}
		if c.Reason == "" {
			status, reason := m.deploymentStatus(ctx)
			c.Reason = reason
			if reason == "" {
				if status.Live != m.info.Commit || status.Busy {
					c.Reason = "Render 正在部署或当前实例不是活动版本。"
				} else {
					c.liveID = status.LiveID
				}
			}
		}
		if c.Reason == "" && apply {
			if head, err := m.mainHead(ctx); err != "" || head != c.Head {
				c.Reason = "主分支已变化，请重新检查。"
			}
		}
		if c.Reason == "" {
			c.Confirmation = randomHex(24)
		}
	}
	return c
}
