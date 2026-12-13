package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"

	"aistudioapi/internal/config"
)

const (
	renderAPI         = "https://api.render.com/v1/services/"
	renderUnavailable = "无法核实 Render 服务和部署状态，请检查服务 ID、权限或限额。"
)

var validServiceID = regexp.MustCompile(`^srv-[a-z0-9]{8,64}$`)
var validDeployID = regexp.MustCompile(`^dep-[a-z0-9]{8,64}$`)

type deployReceipt struct {
	Target   string `json:"target"`
	Previous string `json:"previous"`
	ID       string `json:"id,omitempty"`
	State    string `json:"state"`
}

type renderStatus struct {
	Current    string         `json:"current"`
	Live       string         `json:"live"`
	LiveID     string         `json:"live_id"`
	Busy       bool           `json:"busy"`
	Deployment *deployReceipt `json:"deployment,omitempty"`
}

type renderDeploy struct {
	ID, Status string
	Commit     struct{ ID string }
}

func (m *updateManager) renderEligibility(s *Server, r *http.Request) string {
	if m.info.Mode != "render" {
		return "此部署由外部管理，请按下方方式手动更新。"
	}
	if m.info.Source != "render" || m.info.Platform != "linux/amd64" || m.info.Modified ||
		os.Getenv("RENDER_GIT_REPO_SLUG") != upstreamRepo || os.Getenv("RENDER_GIT_BRANCH") != "main" ||
		os.Getenv("IS_PULL_REQUEST") != "false" || os.Getenv("RENDER_GIT_COMMIT") != m.info.Commit {
		return "仅支持官方 main 分支的 Render Linux amd64 非预览实例。"
	}
	if os.Getenv("AISTUDIO_UPDATE_STATELESS") != "1" || s.Settings.RequestHistory || s.Settings.PersistStats ||
		s.Settings.PersistRotator || s.Settings.AuthFile != "" || !config.UsesShippedConfig() {
		return "未确认无状态运行或存在本地配置、历史等持久数据，已禁止在线替换。"
	}
	s.mu.Lock()
	edited := s.updateGuard.accountsEdited
	s.mu.Unlock()
	if edited {
		return "本进程有本地账号或预设操作，无法确认可从环境重建。请先备份并手动更新。"
	}
	if s.Store == nil {
		return "无法核实本地账号状态。"
	}
	for _, a := range s.Store.List() {
		if a.Source != "environment" {
			return "检测到本地导入账号，不能在线替换。"
		}
	}
	for _, p := range s.Store.Presets() {
		if !p.IsSystem {
			return "检测到本地账号预设，不能在线替换。"
		}
	}
	if m.hostname == "" || !strings.HasSuffix(m.hostname, ".onrender.com") || r.Host != m.hostname || r.Header.Get("Origin") != "https://"+m.hostname {
		return "请使用该服务的默认 HTTPS 域名。"
	}
	if !validServiceID.MatchString(m.serviceID) || m.serviceID != os.Getenv("RENDER_SERVICE_ID") || !secretFormat.MatchString(m.renderKey) {
		return "尚未为当前服务绑定 Render ID 和部署密钥。"
	}
	return ""
}

func (m *updateManager) renderRead(ctx context.Context, path string, out any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, renderAPI+m.serviceID+path, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+m.renderKey)
	res, err := m.client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == 200 && readUpdateJSON(res.Body, out)
}

func (m *updateManager) deploymentStatus(ctx context.Context) (renderStatus, string) {
	var service struct {
		ID, Type, Repo, Branch, RootDir, Suspended, AutoDeploy, AutoDeployTrigger, ImagePath, BuildSourceID string
		ServiceDetails                                                                                      struct {
			Runtime, HealthCheckPath, URL   string
			NumInstances                    int
			Disk, Autoscaling, ParentServer *struct{}
			MaintenanceMode                 struct{ Enabled bool }
			EnvSpecificDetails              struct{ DockerCommand, DockerContext, DockerfilePath, PreDeployCommand string }
		}
	}
	status := renderStatus{Current: m.info.Commit}
	if !m.renderRead(ctx, "", &service) {
		return status, renderUnavailable
	}
	d := service.ServiceDetails
	env := d.EnvSpecificDetails
	if service.ID != m.serviceID || service.Type != "web_service" || service.Suspended != "not_suspended" ||
		strings.TrimSuffix(service.Repo, ".git") != "https://github.com/"+upstreamRepo || service.Branch != "main" ||
		service.ImagePath != "" || service.BuildSourceID != "" || d.Runtime != "docker" || d.URL != "https://"+m.hostname ||
		d.ParentServer != nil || d.MaintenanceMode.Enabled || service.RootDir != "" && service.RootDir != "." ||
		strings.TrimPrefix(env.DockerfilePath, "./") != "Dockerfile" || env.DockerCommand != "" || env.PreDeployCommand != "" ||
		env.DockerContext != "." && env.DockerContext != "./" {
		return status, "Render 服务与官方仓库、主分支或默认 Docker 构建配置不一致。"
	}
	// Both fields may be present during the transition from autoDeploy.
	if service.AutoDeployTrigger == "" && service.AutoDeploy == "" ||
		(service.AutoDeployTrigger != "" && service.AutoDeployTrigger != "off") ||
		(service.AutoDeploy != "" && service.AutoDeploy != "no") {
		return status, "请先在 Render 关闭自动部署，避免重复发布。"
	}
	if d.Disk != nil || d.NumInstances != 1 || d.Autoscaling != nil || d.HealthCheckPath != "/healthz" {
		return status, "仅允许无磁盘、单实例且健康检查为 /healthz 的服务。"
	}
	var deploys []struct{ Deploy renderDeploy }
	if !m.renderRead(ctx, "/deploys?limit=100&status=live&status=created&status=queued&status=build_in_progress&status=pre_deploy_in_progress&status=update_in_progress", &deploys) || len(deploys) >= 100 {
		return status, renderUnavailable
	}
	for _, entry := range deploys {
		dep := entry.Deploy
		if dep.Status != "live" {
			status.Busy = true
			continue
		}
		if status.LiveID != "" || !validDeployID.MatchString(dep.ID) || !fullSHA.MatchString(dep.Commit.ID) {
			return status, renderUnavailable
		}
		status.LiveID = dep.ID
		status.Live = dep.Commit.ID
	}
	if status.LiveID == "" {
		return status, renderUnavailable
	}
	// Another tab (or a lost response) must not consume the only record
	// of failure. Keep at most one terminal receipt until the next submit.
	status.Deployment = m.lastFailure
	if p := m.info.Pending; p != nil {
		status.Deployment = p
		if p.ID != "" {
			var dep renderDeploy
			if !m.renderRead(ctx, "/deploys/"+p.ID, &dep) || dep.ID != p.ID || dep.Commit.ID != p.Target {
				return status, renderUnavailable
			}
			switch dep.Status {
			case "canceled", "build_failed", "pre_deploy_failed", "update_failed", "deactivated":
				p.State = "failed"
				m.lastFailure = p
				m.info.Pending = nil
				m.info.Check = nil
			case "created", "queued", "build_in_progress", "pre_deploy_in_progress", "update_in_progress", "live":
				p.State = dep.Status
			default:
				return status, renderUnavailable
			}
		}
	}
	return status, ""
}

func (m *updateManager) deploy(ctx context.Context, c *updateCheck) (*deployReceipt, bool) {
	data, _ := json.Marshal(map[string]string{"commitId": c.Head})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, renderAPI+m.serviceID+"/deploys", strings.NewReader(string(data)))
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+m.renderKey)
	req.Header.Set("Content-Type", "application/json")
	p := &deployReceipt{Target: c.Head, Previous: c.liveID, State: "uncertain"}
	// A lost response or unexpected body is NOT an invitation to POST again.
	res, err := m.client.Do(req)
	if err != nil {
		return p, true
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == 202:
		// Render documents a queued 202 with no receipt body.
		p.State = "queued"
	case res.StatusCode == 201:
		var dep renderDeploy
		if readUpdateJSON(res.Body, &dep) && validDeployID.MatchString(dep.ID) && dep.Commit.ID == p.Target && dep.ID != p.Previous {
			p.ID = dep.ID
			p.State = "submitted"
		}
	case res.StatusCode >= 400 && res.StatusCode < 500 && res.StatusCode != 408:
		return nil, false
	}
	return p, true
}

// updateGuard is protected by Server.mu. Keep the lock out of handlers and
// network calls; only the final recheck and POST need exclusive admission.
type updateGuard struct {
	edits          int
	accountsEdited bool
	submitting     bool
}

func (s *Server) serveAdminWithUpdateGuard(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || (s.native == nil && (os.Getenv("RENDER") != "true" || os.Getenv("AISTUDIO_UPDATE_STATELESS") != "1")) {
		next(w, r)
		return
	}
	path := r.URL.Path
	account := inAPIFamily(path, "/api/accounts") || inAPIFamily(path, "/accounts") || path == "/rotation/next"
	if !account && !inAPIFamily(path, "/config") && !inAPIFamily(path, "/api-keys") && path != "/api/proxies/global" {
		next(w, r)
		return
	}
	s.mu.Lock()
	if s.updateGuard.submitting {
		s.mu.Unlock()
		s.writeJSON(w, 409, map[string]string{"detail": "正在提交部署，未写入本地设置。"})
		return
	}
	s.updateGuard.edits++
	s.mu.Unlock()
	defer func() {
		// YAML is compared to the installed template. Account changes (even
		// deleting an environment account) cannot be inferred from Source.
		rec, ok := w.(*statusRecorder)
		s.mu.Lock()
		s.updateGuard.edits--
		if account && (!ok || rec.status < 300 || rec.status >= 500) {
			s.updateGuard.accountsEdited = true
		}
		s.mu.Unlock()
	}()
	next(w, r)
}

func (m *updateManager) submitIfIdle(ctx context.Context, s *Server, r *http.Request, proof *updateCheck) (*deployReceipt, string) {
	s.mu.Lock()
	if s.active != 0 || len(s.activeTrackers) != 0 || s.updateGuard.edits != 0 {
		s.mu.Unlock()
		return nil, "仍有模型请求或设置写入，请在空闲时重新检查。"
	}
	s.updateGuard.submitting = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.updateGuard.submitting = false
		s.mu.Unlock()
	}()
	if m.renderEligibility(s, r) != "" || !s.isAdminPasswordSession(r) || ctx.Err() != nil || s.lifetime.Err() != nil {
		return nil, "部署条件已变化或无法复核，未提交。请重新检查版本。"
	}
	receipt, ok := m.deploy(ctx, proof)
	if !ok {
		return nil, "Render 拒绝部署，请检查权限、限额及服务状态。"
	}
	return receipt, ""
}
