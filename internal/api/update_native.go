package api

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"time"

	"aistudioapi/internal/nativeupdate"
)

type nativeControl interface {
	Call(nativeupdate.Request) nativeupdate.Reply
}

var nativeUI fs.FS

// AttachNative is called after binding the service listener, before serving.
// A regular binary or a declared SHA can never qualify via an environment flag.
func (s *Server) AttachNative() error {
	control := os.Getenv(nativeupdate.ControlEnv)
	if control == "" {
		return nil
	}
	b := currentBuild()
	if control != "1" || nativeUI == nil || b.Mode != "standalone" || b.Source != "vcs" || b.Modified || s.Settings.WebPassword == "" {
		return errors.New("invalid launcher configuration")
	}
	link, err := nativeupdate.Connect(b.Commit)
	if err != nil {
		return err
	}
	s.native = link
	s.nativeStarting.Store(&b.Commit)
	return nil
}

// AwaitNative runs with the listener serving health probes. The launcher
// replies only after probation and the active-slot decision.
func (s *Server) AwaitNative() error {
	commit := s.nativeStarting.Load()
	if commit == nil {
		return nil
	}
	reply := s.native.Call(nativeupdate.Request{Action: "ready", Commit: *commit})
	if reply.Error != "" || reply.Commit != *commit || reply.Tag == "" {
		return errors.New("launcher admission failed")
	}
	s.nativeStarting.Store(nil)
	return nil
}

type nativeCandidate struct {
	Tag          string `json:"tag"`
	Commit       string `json:"commit"`
	Confirmation string `json:"confirmation"`
}

func (m *updateManager) nativeStatus(s *Server) *nativeupdate.Reply {
	if s.native == nil {
		return nil
	}
	r := s.native.Call(nativeupdate.Request{Action: "status"})
	if m.info.Mode != "standalone" || m.info.Source != "vcs" || m.info.Modified || r.Commit != m.info.Commit || r.Tag == "" || r.Error != "" {
		return &nativeupdate.Reply{Error: "启动器或已安装版本无法核实，请在主机检查。"}
	}
	return &r
}

func (m *updateManager) nativeCheck(ctx context.Context, s *Server, c *updateCheck) string {
	status := m.nativeStatus(s)
	if status.Error != "" {
		return status.Error
	}
	if status.CleanupPending {
		return "启动器将在下次启动重试清理，请先检查文件权限。"
	}
	if c.Release == "" || !m.release.immutable {
		return "暂无可核实的不可变正式版。不会直接安装 main 或普通附件。"
	}
	if c.Release == status.Tag {
		return "当前已是最新正式版。"
	}
	r := s.native.Call(nativeupdate.Request{Action: "check", Tag: c.Release})
	if r.Error != "" || r.Tag != c.Release || !fullSHA.MatchString(r.Commit) {
		return "未找到适合本平台的更高签名版本，或暂时无法验证。"
	}
	if reason := m.verifyForward(ctx, r.Commit); reason != "" {
		return reason
	}
	c.Native = &nativeCandidate{Tag: r.Tag, Commit: r.Commit, Confirmation: randomHex(24)}
	return ""
}

// The UI can only confirm the previously offered revision. The launcher never
// accepts a client-supplied URL, local path, artifact, command or process ID.
func (m *updateManager) applyNative(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, target, proof string, accepted bool) {
	reject := func(msg string) { s.writeJSON(w, 409, map[string]string{"detail": msg}) }
	c := m.info.Check
	if s.native == nil || !accepted || c == nil || c.Native == nil || c.Native.Confirmation == "" || c.Native.Confirmation != proof || c.Native.Commit != target || time.Since(c.CheckedAt) > 2*time.Minute {
		reject("确认已失效或目标不匹配，请重新检查版本。")
		return
	}
	m.info.Check = nil
	n := c.Native
	if status := m.nativeStatus(s); status.Error != "" || status.CleanupPending {
		reject("当前版本或启动器状态无法核实。")
		return
	}
	q := nativeupdate.Request{Action: "prepare", Tag: n.Tag, Commit: n.Commit}
	prepared := s.native.Call(q)
	if prepared.Error != "" {
		reject("下载或签名、架构、提交、摘要复核失败。")
		return
	}
	activated := false
	defer func() {
		if !activated {
			s.native.Call(nativeupdate.Request{Action: "cancel"})
		}
	}()
	var latest updateCheck
	m.latestRelease(ctx, &latest)
	if prepared.Commit != target || prepared.Tag != n.Tag || latest.Release != n.Tag || !m.release.immutable || m.verifyForward(ctx, target) != "" {
		reject("正式版已变化或无法复核，未切换。请重新检查版本。")
		return
	}
	s.mu.Lock()
	if s.active != 0 || len(s.activeTrackers) != 0 || s.updateGuard.edits != 0 || s.updateGuard.submitting {
		s.mu.Unlock()
		reject("仍有模型请求或设置写入，请在空闲时重新检查。")
		return
	}
	s.updateGuard.submitting = true
	s.mu.Unlock()
	defer func() {
		if !activated {
			s.mu.Lock()
			s.updateGuard.submitting = false
			s.mu.Unlock()
		}
	}()
	if !s.isAdminPasswordSession(r) || ctx.Err() != nil || s.lifetime.Err() != nil {
		reject("会话已失效或请求已取消。")
		return
	}
	// The launcher replies before sending SIGTERM; graceful HTTP shutdown waits
	// for this handler. This acknowledges a request, never successful cutover.
	q.Action = "activate"
	ack := s.native.Call(q)
	if ack.Error != "" || ack.Tag != n.Tag || ack.Commit != target {
		s.writeJSON(w, 502, map[string]string{"detail": "切换状态未知，请重新登录核实本机版本，勿重复提交。"})
		return
	}
	activated = true
	s.writeJSON(w, 202, map[string]string{"target": target, "state": "restarting"})
}
