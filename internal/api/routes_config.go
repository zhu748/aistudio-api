package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
	"aistudioapi/internal/gateway"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/modeldefs"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/upstreamdump"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
	"gopkg.in/yaml.v3"
)

var (
	errKeyNotFound  = errors.New("api key not found")
	errDuplicateKey = errors.New("duplicate api key")
)

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/config" && r.Method == http.MethodGet:
		s.handleConfigGet(w, r)
	case path == "/config/yaml" && r.Method == http.MethodPut:
		s.handleConfigYAMLPut(w, r)
	case path == "/config/reconnect":
		s.handleReconnect(w, r)
	case path == "/config/logging" && r.Method == http.MethodPut:
		s.handleLoggingPut(w, r)
	case path == "/config/anti-truncation":
		s.handleAntiTruncation(w, r)
	case path == "/config/meow-wrap":
		s.handleMeowWrap(w, r)
	case path == "/config/enhancements":
		s.handleEnhancements(w, r)
	case path == "/config/rotator":
		s.handleRotatorConfig(w, r)
	case path == "/config/rotator/sync-defaults":
		s.handleRotatorSyncDefaults(w, r)
	case path == "/config/thinking-levels":
		s.handleThinkingLevels(w, r)
	case path == "/config/keepalive":
		s.handleKeepalive(w, r)
	case path == "/config/cookie-keepalive":
		s.handleCookieKeepalive(w, r)
	case path == "/config/signer-health" && r.Method == http.MethodGet:
		s.writeJSON(w, 200, waa.Default.StateSummary())
	default:
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
	}
}

func (s *Server) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	snapshot := config.Read()
	yamlText, revision := snapshot.Raw, snapshot.Revision
	if s.isAdminPasswordSession(r) {
		yamlText, revision = snapshot.EditorYAML()
	} else {
		yamlText = maskedEditorYAML(snapshot)
		revision = config.MaskedRevision(revision)
	}
	loggingSettings := snapshot.Logging()
	activeWAA := snapshot.ActiveWAAServer()
	signerURL := activeWAA.URL
	if s.Signer != nil {
		signerURL = s.Signer.ServerURL()
		activeWAA.ID = s.signerID
	}
	s.writeJSON(w, 200, map[string]any{
		"port":                   s.Settings.Port,
		"proof_server_url":       logging.RedactText(signerURL),
		"active_signer_server":   map[string]any{"id": activeWAA.ID, "url": logging.RedactText(signerURL)},
		"proxy_configured":       s.globalProxyURL() != "",
		"auth_enabled":           s.authConfigured(s.configuredKeys(snapshot)),
		"web_password_set":       strings.TrimSpace(s.Settings.WebPassword) != "",
		"yaml_content":           yamlText,
		"yaml_revision":          revision,
		"log_level":              loggingSettings.Level,
		"dump_requests":          loggingSettings.DumpRequests,
		"debug_env_active":       loggingSettings.DebugEnvActive,
		"dump_to_file":           loggingSettings.DumpToFile,
		"dump_dir":               loggingSettings.DumpDir,
		"upstream_snapshot_keep": loggingSettings.UpstreamSnapshotKeep,
		"rotator_drift_count":    len(config.DetectRotatorDrift(snapshot.Document)),
	})
}

// Anchors can declare a private value anywhere, not just at the sensitive path.
// A restricted viewer must never receive the source of a redacted alias.
func maskedEditorYAML(snapshot config.Snapshot) string {
	const hidden = "(配置包含不能安全显示的内容，请使用管理密码会话查看原文。)"
	if strings.Contains(snapshot.Raw, "*") {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(snapshot.Raw), &doc); err != nil {
			return hidden
		}
		pending := []*yaml.Node{&doc}
		for len(pending) > 0 {
			n := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if n.Kind == yaml.AliasNode {
				return hidden
			}
			pending = append(pending, n.Content...)
		}
	}
	data, err := yaml.Marshal(maskConfig(snapshot.Document))
	if err != nil {
		return hidden
	}
	return string(data)
}

func (s *Server) protectRevision(r *http.Request, payload map[string]any, name string) map[string]any {
	if v, ok := payload[name].(string); ok && !s.isAdminPasswordSession(r) {
		payload[name] = config.MaskedRevision(v)
	}
	return payload
}

func maskAPIKeyEntry(item any) any {
	switch entry := item.(type) {
	case string:
		return maskAPIKey(entry)
	case map[string]any:
		masked := maps.Clone(entry)
		if key, ok := entry["key"].(string); ok {
			masked["key"] = maskAPIKey(key)
		} else if _, present := entry["key"]; present {
			masked["key"] = "***"
		}
		return masked
	default:
		return "***"
	}
}

func maskConfig(doc map[string]any) map[string]any {
	out := maps.Clone(doc)
	switch keys := out["api_keys"].(type) {
	case []any:
		masked := make([]any, len(keys))
		for i, item := range keys {
			masked[i] = maskAPIKeyEntry(item)
		}
		out["api_keys"] = masked
	case string, map[string]any:
		out["api_keys"] = maskAPIKeyEntry(keys)
	case nil:
	default:
		out["api_keys"] = "***"
	}
	if v, present := out["waa"]; present {
		out["waa"] = maskedSignerSection(v)
	}
	if network, ok := out["network"].(map[string]any); ok {
		masked := maps.Clone(network)
		for _, field := range []string{"proxy_url", "keepalive_url"} {
			if url, ok := network[field].(string); ok {
				masked[field] = logging.RedactText(url)
			}
		}
		out["network"] = masked
	} else if _, present := out["network"]; present {
		out["network"] = "***"
	}
	return out
}

// Only the returned projection is changed; live signer settings remain immutable.
func maskedSignerSection(raw any) any {
	section, ok := raw.(map[string]any)
	if !ok {
		return "***"
	}
	result := maps.Clone(section)
	rawServers, exists := section["servers"]
	if !exists {
		return result
	}
	servers, ok := rawServers.([]any)
	if !ok {
		result["servers"] = "***"
		return result
	}
	views := make([]any, len(servers))
	for i, server := range servers {
		entry, ok := server.(map[string]any)
		if !ok {
			views[i] = "***"
			continue
		}
		m := maps.Clone(entry)
		if rawHeaders, exists := entry["headers"]; exists {
			m["headers"] = "***"
			if headers, ok := rawHeaders.(map[string]any); ok {
				masked := make(map[string]string, len(headers))
				for name := range headers {
					masked[name] = "***"
				}
				m["headers"] = masked
			}
		}
		if _, exists := entry["auth_token_env"]; exists {
			m["auth_token_env"] = "***"
		}
		if url, ok := entry["url"].(string); ok {
			m["url"] = logging.RedactText(url)
		}
		views[i] = m
	}
	result["servers"] = views
	return result
}

func yamlContainsMaskedSecret(doc map[string]any) bool {
	if doc == nil {
		return false
	}
	checkKey := func(v any) bool {
		switch x := v.(type) {
		case string:
			return strings.Contains(x, "***")
		case map[string]any:
			if k, ok := x["key"].(string); ok && strings.Contains(k, "***") {
				return true
			}
		}
		return false
	}
	switch keys := doc["api_keys"].(type) {
	case []any:
		for _, item := range keys {
			if checkKey(item) {
				return true
			}
		}
	default:
		if checkKey(keys) {
			return true
		}
	}
	if network, ok := doc["network"].(map[string]any); ok {
		for _, field := range []string{"proxy_url", "keepalive_url"} {
			if url, ok := network[field].(string); ok && strings.Contains(url, "***") {
				return true
			}
		}
	}
	if section, ok := doc["waa"].(map[string]any); ok {
		if servers, ok := section["servers"].([]any); ok {
			for _, raw := range servers {
				m, _ := raw.(map[string]any)
				if m["auth_token_env"] == "***" || m["headers"] == "***" {
					return true
				}
				if h, ok := m["headers"].(map[string]any); ok {
					for _, v := range h {
						if str, ok := v.(string); ok && str == "***" {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// Serialize persistent changes with live updates, never with the client
// response. Readers can see the new values even while the caller is stalled.
func (s *Server) withLiveConfig(fn func()) {
	s.configApplyMu.Lock()
	defer s.configApplyMu.Unlock()
	fn()
}

func (s *Server) applyProxy(proxy string) {
	s.mu.Lock()
	s.Settings.ProxyURL = proxy
	if s.Client != nil && s.Client.Session != nil {
		s.Client.Session.SetGlobalProxy(proxy)
	}
	s.mu.Unlock()
}

func (s *Server) applyKeepalive(keepalive config.KeepaliveSettings, override bool) {
	s.mu.Lock()
	changed := s.Settings.KeepaliveURL != keepalive.URL ||
		s.Settings.KeepaliveInterval != keepalive.Interval ||
		s.Settings.KeepaliveAllowPrivate != keepalive.AllowPrivate
	s.Settings.KeepaliveURL = keepalive.URL
	s.Settings.KeepaliveInterval = keepalive.Interval
	s.Settings.KeepaliveAllowPrivate = keepalive.AllowPrivate
	s.keepaliveOverride = override
	s.mu.Unlock()
	if changed && s.OnKeepaliveChange != nil {
		s.OnKeepaliveChange(keepalive.URL, keepalive.Interval, keepalive.AllowPrivate)
	}
}

func (s *Server) applyLogging(ls config.LoggingSettings) {
	logging.SetLevel(ls.Level)
	dir := s.Settings.DumpDir
	if dir == "" {
		dir = ls.DumpDir
	}
	if s.Settings != nil {
		gateway.ConfigureDumpDir(s.Settings.DataDir, dir)
	}
	upstreamdump.Prune(ls.UpstreamSnapshotKeep)
	if (ls.DumpToFile || s.Settings.DumpToFile) && dir != "" {
		if err := logging.StartFileLogging(dir); err != nil {
			logging.Warning("config", "failed to open log file: %v", err)
		}
	} else {
		logging.StopFileLogging()
	}
}

func (s *Server) handleConfigYAMLPut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		YAMLContent  *string `json:"yaml_content"`
		BaseRevision *string `json:"base_revision"`
	}
	if err := decodeBody(r, &body); err != nil || body.YAMLContent == nil {
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeJSON(w, 413, map[string]any{"detail": "配置内容过大"})
			return
		}
		s.writeJSON(w, 400, map[string]any{"detail": "yaml_content is required"})
		return
	}
	doc, save, err := config.PrepareYAML(*body.YAMLContent)
	if err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "YAML 解析失败: " + err.Error()})
		return
	}
	if !s.isAdminPasswordSession(r) && yamlContainsMaskedSecret(doc) {
		s.writeJSON(w, 400, map[string]any{"detail": "检测到已脱敏的凭据占位符（***），请先设置管理密码并以管理会话编辑原始配置"})
		return
	}
	after, _ := doc["network"].(map[string]any)
	if grace, present := after["disconnect_grace_seconds"]; present {
		n, ok := grace.(int)
		if !ok || n < 0 || n > 120 {
			s.writeJSON(w, 400, map[string]any{"detail": "disconnect_grace_seconds 必须是 0 至 120 的整数"})
			return
		}
	}
	newProxy, _ := after["proxy_url"].(string)
	newProxy = strings.TrimSpace(newProxy)
	if newProxy != "" && !validProxy(newProxy) {
		s.writeJSON(w, 400, map[string]any{"detail": "代理地址无效"})
		return
	}

	// Do not retain a second copy of the submitted text while waiting for the lock.
	base := body.BaseRevision
	var rev string
	s.withLiveConfig(func() {
		before := config.NetworkSettings()
		rev, err = save(base)
		if err != nil {
			return
		}
		s.applyLogging((config.Snapshot{Document: doc}).Logging())
		oldProxy, _ := before["proxy_url"].(string)
		if strings.TrimSpace(oldProxy) != newProxy {
			s.applyProxy(newProxy)
		}
		keepalive := config.KeepaliveFromYAML(after)
		if keepalive != config.KeepaliveFromYAML(before) {
			s.applyKeepalive(keepalive.WithEnvironment(), false)
		}
	})
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "服务器配置已变化，未写入；请先复制草稿并载入最新配置"})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败: " + err.Error()})
		return
	}
	s.writeJSON(w, 200, s.protectRevision(r, map[string]any{"ok": true, "message": "配置已保存并重载", "yaml_revision": rev}, "yaml_revision"))
}

func reconnectPayload(snapshot config.Snapshot) map[string]any {
	network, _ := snapshot.Document["network"].(map[string]any)
	value, source := config.DisconnectGrace(network)
	var baseRev any
	if field := snapshot.ReconnectRevision(); field != "" {
		baseRev = field
	}
	return map[string]any{"disconnect_grace_seconds": value, "source": source, "base_revision": baseRev}
}

func (s *Server) handleReconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.writeJSON(w, 200, s.protectRevision(r, reconnectPayload(config.Read()), "base_revision"))
		return
	}
	if !s.requireJSONMethod(w, r, http.MethodPut) {
		return
	}
	var fields map[string]json.RawMessage
	var seconds *int
	var base string
	if err := decodeBody(r, &fields); err != nil || len(fields) != 2 || json.Unmarshal(fields["disconnect_grace_seconds"], &seconds) != nil || seconds == nil || *seconds < 0 || *seconds > 120 || json.Unmarshal(fields["base_revision"], &base) != nil || len(base) != 64 {
		s.writeJSON(w, 400, map[string]any{"detail": "disconnect_grace_seconds 必须是 0 至 120 的整数，并且必须提交当前配置版本"})
		return
	}
	if _, err := hex.DecodeString(base); err != nil || base != strings.ToLower(base) {
		s.writeJSON(w, 400, map[string]any{"detail": "base_revision 不是有效的配置版本"})
		return
	}
	saved, err := config.EditReconnect(base, *seconds)
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "服务器配置已变化，未写入；请先复制草稿并载入最新配置"})
		return
	}
	if errors.Is(err, config.ErrNetworkEditUnsupported) {
		s.writeJSON(w, 409, map[string]any{"detail": err.Error()})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "无法保存断线宽限期，请检查文件权限后重试"})
		return
	}
	s.writeJSON(w, 200, s.protectRevision(r, reconnectPayload(saved), "base_revision"))
}

func (s *Server) handleLoggingPut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Level                *string `json:"level"`
		DumpRequests         *bool   `json:"dump_requests"`
		DumpToFile           *bool   `json:"dump_to_file"`
		DumpDir              *string `json:"dump_dir"`
		UpstreamSnapshotKeep *int    `json:"upstream_snapshot_keep"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	var settings config.LoggingSettings
	var err error
	s.withLiveConfig(func() {
		settings, err = config.UpdateLogging(body.Level, body.DumpRequests, body.DumpToFile, body.DumpDir, body.UpstreamSnapshotKeep)
		if err == nil {
			s.applyLogging(settings)
		}
	})
	if err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
		return
	}
	s.writeJSON(w, 200, map[string]any{
		"ok": true, "log_level": settings.Level, "dump_requests": settings.DumpRequests,
		"debug_env_active": settings.DebugEnvActive,
		"dump_to_file":     settings.DumpToFile, "dump_dir": settings.DumpDir,
		"upstream_snapshot_keep": settings.UpstreamSnapshotKeep,
	})
}

func (s *Server) buildAntiTruncationPayload(snapshot config.Snapshot) map[string]any {
	atCfg := application.AntiTruncationSettingsFrom(snapshot)
	variantModels := atCfg.Models
	if variantModels == nil {
		variantModels = []string{}
	}
	available := make([]map[string]any, 0)
	if s.Discovery != nil {
		for _, m := range s.Discovery.Models() {
			id, _ := m["id"].(string)
			display, _ := m["displayName"].(string)
			if m["is_image_model"] == true || m["is_video_model"] == true || m["is_audio_model"] == true {
				continue
			}
			if id == "" {
				id, _ = m["name"].(string)
			}
			id = strings.TrimPrefix(id, "models/")
			if id == "" {
				continue
			}
			if display == "" {
				display = id
			}
			available = append(available, map[string]any{"id": id, "displayName": display})
		}
	}
	return map[string]any{
		"enabled":          atCfg.Enabled,
		"tool_name":        atCfg.ToolName,
		"preset_tool_name": atCfg.PresetToolName,
		"meow_compat":      atCfg.MeowCompat,
		"tag_stop":         atCfg.TagStop,
		"variants":         map[string]any{"enabled": atCfg.Variants, "models": variantModels},
		"available_models": available,
		"yaml_revision":    snapshot.Revision,
	}
}

func (s *Server) handleAntiTruncation(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.writeJSON(w, 200, s.protectRevision(r, s.buildAntiTruncationPayload(config.Read()), "yaml_revision"))
		return
	}
	if !s.requireJSONMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		Enabled        *bool   `json:"enabled"`
		ToolName       *string `json:"tool_name"`
		PresetToolName *string `json:"preset_tool_name"`
		MeowCompat     *bool   `json:"meow_compat"`
		TagStop        *struct {
			Enabled   *bool   `json:"enabled"`
			Tag       *string `json:"tag"`
			Count     *int    `json:"count"`
			ExemptTag *string `json:"exempt_tag"`
		} `json:"tag_stop"`
		VariantsEnabled *bool    `json:"variants_enabled"`
		Models          []string `json:"models"`
		BaseRevision    *string  `json:"base_revision"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	if body.PresetToolName != nil {
		if err := application.ValidateTransportToolName(strings.TrimSpace(*body.PresetToolName)); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
	}
	var validationErr error
	saved, err := config.Edit(body.BaseRevision, func(doc map[string]any) error {
		at, _ := doc["anti_truncation"].(map[string]any)
		if at == nil {
			at = map[string]any{}
		}
		if body.Enabled != nil {
			at["enabled"] = *body.Enabled
		}
		if body.ToolName != nil && strings.TrimSpace(*body.ToolName) != "" {
			at["tool_name"] = strings.TrimSpace(*body.ToolName)
		}
		if body.PresetToolName != nil {
			at["preset_tool_name"] = strings.TrimSpace(*body.PresetToolName)
		}
		if body.MeowCompat != nil {
			at["meow_compat"] = *body.MeowCompat
		}
		if body.TagStop != nil {
			currentTS := application.AntiTruncationSettingsFrom(config.Snapshot{Document: doc}).TagStop
			if body.TagStop.Enabled != nil {
				currentTS.Enabled = *body.TagStop.Enabled
			}
			if body.TagStop.Tag != nil {
				currentTS.Tag = strings.TrimSpace(*body.TagStop.Tag)
			}
			if body.TagStop.Count != nil {
				currentTS.Count = *body.TagStop.Count
			}
			if body.TagStop.ExemptTag != nil {
				currentTS.ExemptTag = strings.TrimSpace(*body.TagStop.ExemptTag)
			}
			if err := application.ValidateTagStopRule(currentTS); err != nil {
				validationErr = err
				return err
			}
			at["tag_stop"] = map[string]any{
				"enabled":    currentTS.Enabled,
				"tag":        currentTS.Tag,
				"count":      currentTS.Count,
				"exempt_tag": currentTS.ExemptTag,
			}
		}
		variants, _ := at["model_variants"].(map[string]any)
		if variants == nil {
			variants = map[string]any{}
		}
		if body.VariantsEnabled != nil {
			variants["enabled"] = *body.VariantsEnabled
		}
		if body.Models != nil {
			variants["models"] = body.Models
		}
		at["model_variants"] = variants
		doc["anti_truncation"] = at
		return nil
	})
	if validationErr != nil {
		s.writeJSON(w, 400, map[string]any{"detail": validationErr.Error()})
		return
	}
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "服务器传输配置已变化，未写入；请先读取最新值"})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
		return
	}
	resp := s.buildAntiTruncationPayload(saved)
	resp["ok"] = true
	s.writeJSON(w, 200, s.protectRevision(r, resp, "yaml_revision"))
}

func (s *Server) buildMeowWrapPayload(snapshot config.Snapshot) map[string]any {
	cfg := application.MeowWrapSettingsFrom(snapshot)
	return map[string]any{
		"enabled":        cfg.Enabled,
		"deep_think":     cfg.DeepThink,
		"custom_persona": cfg.CustomPersona,
		"env_override":   application.MeowWrapEnvOverride(),
		"yaml_revision":  snapshot.Revision,
	}
}

func (s *Server) handleMeowWrap(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.writeJSON(w, 200, s.protectRevision(r, s.buildMeowWrapPayload(config.Read()), "yaml_revision"))
		return
	}
	if !s.requireJSONMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		Enabled       *bool   `json:"enabled"`
		DeepThink     *bool   `json:"deep_think"`
		CustomPersona *string `json:"custom_persona"`
		BaseRevision  *string `json:"base_revision"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	if body.CustomPersona != nil {
		if err := application.ValidateMeowCustomPersona(*body.CustomPersona); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
	}
	saved, err := config.Edit(body.BaseRevision, func(doc map[string]any) error {
		mw, _ := doc["meow_wrap"].(map[string]any)
		if mw == nil {
			mw = map[string]any{}
		}
		if body.Enabled != nil {
			mw["enabled"] = *body.Enabled
		}
		if body.DeepThink != nil {
			mw["deep_think"] = *body.DeepThink
		}
		if body.CustomPersona != nil {
			mw["custom_persona"] = strings.TrimSpace(*body.CustomPersona)
		}
		doc["meow_wrap"] = mw
		return nil
	})
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "服务器小猫套壳配置已变化，未写入；请先读取最新值"})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
		return
	}
	resp := s.buildMeowWrapPayload(saved)
	resp["ok"] = true
	s.writeJSON(w, 200, s.protectRevision(r, resp, "yaml_revision"))
}

func (s *Server) buildEnhancementsPayload(snapshot config.Snapshot) map[string]any {
	cr := config.CacheReplayConfigFrom(snapshot)
	stats := map[string]int{
		"stream_active":   0,
		"stream_ready":    0,
		"complete_active": 0,
		"complete_ready":  0,
	}
	if s.cacheReplay != nil {
		stats = s.cacheReplay.stats()
	}
	return map[string]any{
		"hide_native_thinking": map[string]any{
			"enabled": config.HideNativeThinkingFrom(snapshot),
		},
		"cache_replay": map[string]any{
			"enabled":     cr.Enabled,
			"ttl_seconds": cr.TTLSeconds,
			"max_entries": cr.MaxEntries,
			"stats":       stats,
		},
		"yaml_revision": snapshot.Revision,
	}
}

func (s *Server) handleEnhancements(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.writeJSON(w, 200, s.protectRevision(r, s.buildEnhancementsPayload(config.Read()), "yaml_revision"))
		return
	}
	if !s.requireJSONMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		HideNativeThinking *struct {
			Enabled *bool `json:"enabled"`
		} `json:"hide_native_thinking"`
		CacheReplay *struct {
			Enabled    *bool `json:"enabled"`
			TTLSeconds *int  `json:"ttl_seconds"`
			MaxEntries *int  `json:"max_entries"`
		} `json:"cache_replay"`
		BaseRevision *string `json:"base_revision"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	if body.CacheReplay != nil {
		if err := config.ValidateCacheReplayInput(body.CacheReplay.TTLSeconds, body.CacheReplay.MaxEntries); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
	}
	saved, err := config.Edit(body.BaseRevision, func(doc map[string]any) error {
		enh, _ := doc["enhancements"].(map[string]any)
		if enh == nil {
			enh = map[string]any{}
		}
		if body.HideNativeThinking != nil && body.HideNativeThinking.Enabled != nil {
			hnt, _ := enh["hide_native_thinking"].(map[string]any)
			if hnt == nil {
				hnt = map[string]any{}
			}
			hnt["enabled"] = *body.HideNativeThinking.Enabled
			enh["hide_native_thinking"] = hnt
		}
		if body.CacheReplay != nil {
			cr, _ := enh["cache_replay"].(map[string]any)
			if cr == nil {
				cr = map[string]any{}
			}
			if body.CacheReplay.Enabled != nil {
				cr["enabled"] = *body.CacheReplay.Enabled
			}
			if body.CacheReplay.TTLSeconds != nil {
				cr["ttl_seconds"] = *body.CacheReplay.TTLSeconds
			}
			if body.CacheReplay.MaxEntries != nil {
				cr["max_entries"] = *body.CacheReplay.MaxEntries
			}
			enh["cache_replay"] = cr
		}
		doc["enhancements"] = enh
		return nil
	})
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "服务器增强配置已变化，未写入；请先读取最新值"})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
		return
	}
	if body.CacheReplay != nil && body.CacheReplay.Enabled != nil && !*body.CacheReplay.Enabled && s.cacheReplay != nil {
		s.cacheReplay.clearCompleted()
	}
	resp := s.buildEnhancementsPayload(saved)
	resp["ok"] = true
	s.writeJSON(w, 200, s.protectRevision(r, resp, "yaml_revision"))
}

func (s *Server) buildRotatorConfigPayload(snapshot config.Snapshot) map[string]any {
	defRot, defTQ, _ := config.DefaultRotatorAndQuotas()
	drift := config.DetectRotatorDrift(snapshot.Document)
	if drift == nil {
		drift = []config.RotatorDriftItem{}
	}
	now := time.Now()
	return map[string]any{
		"yaml_revision": snapshot.Revision,
		"rotator":       config.EffectiveRotatorMap(snapshot.Document),
		"tier_quotas":   config.EffectiveTierQuotasMap(snapshot.Document),
		"defaults": map[string]any{
			"rotator":     defRot,
			"tier_quotas": defTQ,
		},
		"drift": drift,
		"reset_info": map[string]any{
			"timezone":            "America/Los_Angeles",
			"next_reset_at":       rotator.NextResetISO(now),
			"seconds_until_reset": rotator.SecondsUntilReset(now),
		},
	}
}

func (s *Server) handleRotatorConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.writeJSON(w, 200, s.protectRevision(r, s.buildRotatorConfigPayload(config.Read()), "yaml_revision"))
		return
	}
	if !s.requireJSONMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		BaseRevision *string        `json:"base_revision"`
		Rotator      map[string]any `json:"rotator"`
		TierQuotas   map[string]any `json:"tier_quotas"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	if body.Rotator == nil && body.TierQuotas == nil {
		s.writeJSON(w, 400, map[string]any{"detail": "至少需要提供 rotator 或 tier_quotas"})
		return
	}
	if err := config.ValidateRotatorAndQuotas(body.Rotator, body.TierQuotas); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
		return
	}
	saved, err := config.Edit(body.BaseRevision, func(doc map[string]any) error {
		if body.Rotator != nil {
			doc["rotator"] = config.NormalizeWholeNumbers(body.Rotator)
		}
		if body.TierQuotas != nil {
			doc["tier_quotas"] = config.NormalizeWholeNumbers(body.TierQuotas)
		}
		return nil
	})
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "服务器配置已变化，未写入；请先重新读取最新值"})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
		return
	}
	resp := s.buildRotatorConfigPayload(saved)
	resp["ok"] = true
	s.writeJSON(w, 200, s.protectRevision(r, resp, "yaml_revision"))
}

func (s *Server) handleRotatorSyncDefaults(w http.ResponseWriter, r *http.Request) {
	if !s.requireJSONMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		BaseRevision      *string `json:"base_revision"`
		SyncRotator       *bool   `json:"sync_rotator"`
		SyncQuotas        *bool   `json:"sync_quotas"`
		PreserveOverrides *bool   `json:"preserve_overrides"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	// Both sections default to true. An empty or null body must never
	// replace a user's scheduling policy with the bundled defaults.
	if body.BaseRevision == nil || len(*body.BaseRevision) != 64 {
		s.writeJSON(w, 400, map[string]any{"detail": "同步默认值前请先读取调度配置并提交 base_revision"})
		return
	}
	syncRot := true
	if body.SyncRotator != nil {
		syncRot = *body.SyncRotator
	}
	syncQuotas := true
	if body.SyncQuotas != nil {
		syncQuotas = *body.SyncQuotas
	}
	preserveOverrides := true
	if body.PreserveOverrides != nil {
		preserveOverrides = *body.PreserveOverrides
	}
	if !syncRot && !syncQuotas {
		s.writeJSON(w, 400, map[string]any{"detail": "至少选择同步调度策略或参考配额表之一"})
		return
	}
	saved, err := config.Edit(body.BaseRevision, func(doc map[string]any) error {
		return config.SyncRotatorDefaults(doc, syncRot, syncQuotas, preserveOverrides)
	})
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "服务器配置已变化，未同步；请先重新读取最新值"})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "同步默认配置失败"})
		return
	}
	resp := s.buildRotatorConfigPayload(saved)
	resp["ok"] = true
	s.writeJSON(w, 200, s.protectRevision(r, resp, "yaml_revision"))
}

func thinkingLevelName(v any) string {
	switch x := v.(type) {
	case int:
		return wire.ThinkingLevel(x).Name()
	case int64:
		return wire.ThinkingLevel(x).Name()
	case float64:
		if x != float64(int(x)) {
			return ""
		}
		return wire.ThinkingLevel(x).Name()
	case string:
		upper := strings.ToUpper(strings.TrimSpace(x))
		if upper == "" || upper == "NONE" || upper == "OFF" || upper == "DISABLED" {
			return ""
		}
		if n, err := strconv.Atoi(upper); err == nil {
			return wire.ThinkingLevel(n).Name()
		}
		switch upper {
		case "VERYHIGH":
			return "VERY_HIGH"
		case "MIN", "MINIMUM":
			return "MINIMAL"
		case "EXTRAHIGH", "MAX", "MAXIMUM", "XHIGH":
			return "EXTRA_HIGH"
		}
		return upper
	default:
		return ""
	}
}

func extractThinkingConfigLevel(raw any) string {
	switch tc := raw.(type) {
	case map[string]any:
		for _, k := range []string{"level", "thinking_level", "thinkingLevel"} {
			if name := thinkingLevelName(tc[k]); name != "" {
				return name
			}
		}
	case []any:
		if len(tc) > wire.ThinkingLevelSlot {
			return thinkingLevelName(tc[wire.ThinkingLevelSlot])
		}
	}
	return ""
}

// Display [] even without a declaration. Only a declared list constrains edits.
func (s *Server) selectableThinkingLevels(model string, raw any) ([]int, bool) {
	out := []int{}
	switch list := raw.(type) {
	case []int:
		out = append(out, list...)
	case []any:
		for _, x := range list {
			switch n := x.(type) {
			case int:
				out = append(out, n)
			case int64:
				out = append(out, int(n))
			case float64:
				out = append(out, int(n))
			}
		}
	default:
		return out, false
	}
	// Live catalogs use a leading 6 as an off marker. Filter before sorting
	// or it becomes indistinguishable from a selectable EXTRA_HIGH level.
	out = s.Discovery.FilterThinkingLevels(model, out)
	slices.Sort(out)
	return out, true
}

func isThinkingLock(v any) bool { return intFromAny(v) == wire.GCThinkingConfig }

// An explicit list, even an empty one, replaces inherited locks.
func explicitThinkingLock(raw any) (locked, set bool) {
	switch locks := raw.(type) {
	case []any:
		return slices.ContainsFunc(locks, isThinkingLock), true
	case []int:
		return slices.Contains(locks, wire.GCThinkingConfig), true
	}
	return false, false
}

// Keep the previous JSON key order without building and sorting a map for
// each model. In particular, an inherited lock is null, not false.
type thinkingLevelRow struct {
	DefaultLevel    any     `json:"defaultLevel"`
	DisplayName     string  `json:"displayName"`
	EffectiveLevel  *string `json:"effectiveLevel"`
	EffectiveLocked bool    `json:"effectiveLocked"`
	ID              string  `json:"id"`
	IsAudioModel    bool    `json:"isAudioModel"`
	IsImageModel    bool    `json:"isImageModel"`
	IsVideoModel    bool    `json:"isVideoModel"`
	Level           *string `json:"level"`
	Locked          *bool   `json:"locked"`
	Source          string  `json:"source"`
	SupportedLevels []int   `json:"supportedLevels"`
}

func (s *Server) buildThinkingLevelsPayload(snapshot config.Snapshot) map[string]any {
	doc := snapshot.Document
	md, _ := doc["model_defaults"].(map[string]any)
	rawModels, _ := md["models"].(map[string]any)
	configuredNames := modeldefs.ConfiguredModelKeys(rawModels)
	var catalog []map[string]any
	if s.Discovery != nil {
		catalog = s.Discovery.Models()
	}
	known := make(map[string]bool, len(catalog))
	models := make([]thinkingLevelRow, 0, len(catalog))
	for _, m := range catalog {
		id, _ := m["id"].(string)
		normID := modeldefs.NormalizeModelName(id)
		if normID == "" || known[normID] {
			continue
		}
		known[normID] = true
		// Explicit model-level override in config.yaml
		var modelEntry map[string]any
		if k, exists := configuredNames[normID]; exists {
			modelEntry, _ = rawModels[k].(map[string]any)
		}
		gc, _ := modelEntry["generation_config_defaults"].(map[string]any)
		explicitLevel := extractThinkingConfigLevel(gc["thinking_config"])

		// A cleared slot overrides both the merged default and its lock.
		// A budget-only value can still be locked without a named level.
		resolved := modeldefs.ResolveDefaultsFrom(snapshot, id)
		effLevel := extractThinkingConfigLevel(modeldefs.EffectiveGenerationConfigOverrides(resolved)["thinking_config"])
		_, effLocked := modeldefs.LockedGenerationConfigOverrides(resolved)["thinking_config"]
		levels, _ := s.selectableThinkingLevels(normID, m["thinkingLevels"])
		row := thinkingLevelRow{
			ID: id, DefaultLevel: m["defaultThinkingLevel"],
			SupportedLevels: levels,
			EffectiveLocked: effLocked, Source: "default",
		}
		row.DisplayName, _ = m["displayName"].(string)
		row.IsImageModel, _ = m["is_image_model"].(bool)
		row.IsVideoModel, _ = m["is_video_model"].(bool)
		row.IsAudioModel, _ = m["is_audio_model"].(bool)
		if explicitLevel != "" {
			row.Level = new(explicitLevel)
		}
		if locked, set := explicitThinkingLock(modelEntry["lock_generation_config_indexes"]); set {
			row.Locked = new(locked)
		}
		if effLevel != "" {
			row.EffectiveLevel = new(effLevel)
			row.Source = "profile"
			if explicitLevel != "" {
				row.Source = "model"
			}
		}
		models = append(models, row)
	}
	unlisted := []string{}
	for norm, k := range configuredNames {
		if known[norm] {
			continue
		}
		entry, _ := rawModels[k].(map[string]any)
		gc, _ := entry["generation_config_defaults"].(map[string]any)
		_, thinking := gc["thinking_config"]
		_, hasLock := explicitThinkingLock(entry["lock_generation_config_indexes"])
		if thinking || hasLock {
			unlisted = append(unlisted, norm)
		}
	}
	sort.Strings(unlisted)
	return map[string]any{"models": models, "unlisted": unlisted}
}

// Validate the panel's canonical names without changing how unknown stored
// names are displayed. Zero is reserved for clearing an explicit level.
func thinkingLevelCode(name string) wire.ThinkingLevel {
	for level := wire.ThinkingLow; level <= wire.ThinkingExtraHigh; level++ {
		if level.Name() == name {
			return level
		}
	}
	return 0
}

func (s *Server) supportedThinkingLevels(catalog []map[string]any) map[string][]int {
	supported := make(map[string][]int, len(catalog))
	for _, m := range catalog {
		id, _ := m["id"].(string)
		if key := modeldefs.NormalizeModelName(id); key != "" {
			if levels, declared := s.selectableThinkingLevels(key, m["thinkingLevels"]); declared {
				supported[key] = levels
			}
		}
	}
	return supported
}

func (s *Server) handleThinkingLevels(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		refresh := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh")))
		if (refresh == "1" || refresh == "true") && s.Discovery != nil {
			s.Discovery.InvalidateCache()
			s.Discovery.Refresh(r.Context())
		}
		s.writeJSON(w, 200, s.buildThinkingLevelsPayload(config.Read()))
		return
	}
	if !s.requireJSONMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		Models []map[string]any `json:"models"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	var supportedByModel map[string][]int
	type validatedItem struct {
		key      string
		level    wire.ThinkingLevel
		hasLevel bool // present with a zero code means explicit null
		hasLock  bool
		locked   bool
	}
	validated := make([]validatedItem, 0, len(body.Models))
	for _, item := range body.Models {
		model, _ := item["model"].(string)
		model = strings.TrimSpace(model)
		if model == "" {
			s.writeJSON(w, 400, map[string]any{"detail": "缺少模型 ID"})
			return
		}
		key := modeldefs.NormalizeModelName(model)
		rawLevel, hasLevel := item["level"]
		v := validatedItem{key: key, hasLevel: hasLevel}
		if rawLevel != nil {
			name := thinkingLevelName(rawLevel)
			v.level = thinkingLevelCode(name)
			if v.level == 0 {
				s.writeJSON(w, 400, map[string]any{"detail": "模型 " + model + " 的思考档位不合法: " + name})
				return
			}
			// Lock-only edits and resets need no catalog before the write.
			if supportedByModel == nil && s.Discovery != nil {
				supportedByModel = s.supportedThinkingLevels(s.Discovery.Models())
			}
			if levels, known := supportedByModel[key]; known {
				if _, ok := slices.BinarySearch(levels, int(v.level)); !ok {
					s.writeJSON(w, 400, map[string]any{"detail": "模型 " + model + " 不支持思考档位 " + name})
					return
				}
			}
		}
		if locked := item["locked"]; locked != nil {
			v.locked, v.hasLock = locked.(bool)
			if !v.hasLock {
				s.writeJSON(w, 400, map[string]any{"detail": "locked 必须为布尔值或 null"})
				return
			}
		}
		validated = append(validated, v)
	}
	saved, err := config.Edit(nil, func(doc map[string]any) error {
		md, _ := doc["model_defaults"].(map[string]any)
		if md == nil {
			md = map[string]any{}
		}
		models, _ := md["models"].(map[string]any)
		if models == nil {
			models = map[string]any{}
		}
		names := modeldefs.ConfiguredModelKeys(models)
		for _, item := range validated {
			key := item.key
			if k, exists := names[key]; exists {
				key = k
			}
			entry, _ := models[key].(map[string]any)
			if entry == nil {
				entry = map[string]any{}
			}
			if item.hasLevel {
				gc, _ := entry["generation_config_defaults"].(map[string]any)
				if item.level == 0 {
					if gc != nil {
						delete(gc, "thinking_config")
						if len(gc) == 0 {
							delete(entry, "generation_config_defaults")
						}
					}
				} else {
					if gc == nil {
						gc = map[string]any{}
					}
					if existing, ok := gc["thinking_config"].([]any); ok {
						for len(existing) <= wire.ThinkingLevelSlot {
							existing = append(existing, nil)
						}
						existing[wire.ThinkingLevelSlot] = int(item.level)
						gc["thinking_config"] = existing
					} else {
						tc, _ := gc["thinking_config"].(map[string]any)
						if tc == nil {
							tc = map[string]any{}
						}
						tc["level"] = item.level.Name()
						gc["thinking_config"] = tc
					}
					entry["generation_config_defaults"] = gc
				}
			}
			if item.hasLock {
				locks := []any{}
				if existing, ok := entry["lock_generation_config_indexes"].([]any); ok {
					locks = append(locks, existing...)
				} else {
					// Seed from resolved profile locks so adding/removing thinking lock
					// does not wipe unrelated profile-locked generation_config indexes.
					for _, idx := range modeldefs.ResolveDefaults(key).LockGenerationConfigIndexes {
						locks = append(locks, idx)
					}
				}
				if item.locked {
					if !slices.ContainsFunc(locks, isThinkingLock) {
						locks = append(locks, wire.GCThinkingConfig)
					}
				} else {
					locks = slices.DeleteFunc(locks, isThinkingLock)
				}
				// Keep explicit [] on unlock, even if the profile has no locks.
				entry["lock_generation_config_indexes"] = locks
			}
			if len(entry) == 0 {
				delete(models, key)
			} else {
				models[key] = entry
			}
		}
		md["models"] = models
		doc["model_defaults"] = md
		return nil
	})
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
		return
	}
	resp := s.buildThinkingLevelsPayload(saved)
	resp["ok"] = true
	s.writeJSON(w, 200, resp)
}

func keepaliveEnvOverrides() map[string]string {
	overrides := map[string]string{}
	for field, name := range map[string]string{
		"url":           "AISTUDIO_KEEPALIVE_URL",
		"interval":      "AISTUDIO_KEEPALIVE_INTERVAL",
		"allow_private": "AISTUDIO_KEEPALIVE_ALLOW_PRIVATE",
	} {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			overrides[field] = name
		}
	}
	return overrides
}

func (s *Server) keepalivePayload(snapshot config.Snapshot, r *http.Request) map[string]any {
	network, _ := snapshot.Document["network"].(map[string]any)
	stored := config.KeepaliveFromYAML(network)
	s.mu.Lock()
	urlVal := s.Settings.KeepaliveURL
	intervalVal := s.Settings.KeepaliveInterval
	allowPrivate := s.Settings.KeepaliveAllowPrivate
	override := s.keepaliveOverride
	s.mu.Unlock()
	_, accepted := config.ValidateKeepaliveURL(urlVal, allowPrivate)
	if !s.isAdminPasswordSession(r) {
		urlVal = logging.RedactText(urlVal)
		stored.URL = logging.RedactText(stored.URL)
	}
	return map[string]any{
		"url": urlVal, "interval": intervalVal, "allow_private": allowPrivate,
		"yaml_revision": snapshot.Revision,
		"yaml_url":      stored.URL, "yaml_interval": stored.Interval, "yaml_allow_private": stored.AllowPrivate,
		"running": accepted, "env_overrides": keepaliveEnvOverrides(), "runtime_override_active": override,
	}
}

func (s *Server) handleKeepalive(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		var payload map[string]any
		s.withLiveConfig(func() {
			payload = s.protectRevision(r, s.keepalivePayload(config.Read(), r), "yaml_revision")
		})
		s.writeJSON(w, 200, payload)
		return
	}
	if !s.requireJSONMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		URL          string  `json:"url"`
		Interval     *int    `json:"interval"`
		AllowPrivate bool    `json:"allow_private"`
		BaseRevision *string `json:"base_revision"`
	}
	defaultInterval := 60
	body.Interval = &defaultInterval
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	if body.Interval == nil || *body.Interval < 5 || *body.Interval > 86400 {
		s.writeJSON(w, 400, map[string]any{"detail": "interval must be between 5 and 86400 seconds"})
		return
	}
	body.URL = strings.TrimSpace(body.URL)
	if body.URL != "" {
		if !s.isAdminPasswordSession(r) && strings.Contains(body.URL, "***") {
			s.writeJSON(w, 400, map[string]any{"detail": "不能保存已经脱敏的保活地址"})
			return
		}
		if _, ok := config.ValidateKeepaliveURL(body.URL, body.AllowPrivate); !ok {
			s.writeJSON(w, 400, map[string]any{"detail": "保活 URL 无效或指向禁止访问的内网/元数据地址"})
			return
		}
	}
	var payload map[string]any
	var err error
	s.withLiveConfig(func() {
		var saved config.Snapshot
		saved, err = config.EditNetwork(body.BaseRevision, map[string]any{
			"keepalive_url": body.URL, "keepalive_interval": *body.Interval, "keepalive_allow_private": body.AllowPrivate,
		})
		if err == nil {
			s.applyKeepalive(config.KeepaliveSettings{URL: body.URL, Interval: *body.Interval, AllowPrivate: body.AllowPrivate}, true)
			payload = s.protectRevision(r, s.keepalivePayload(saved, r), "yaml_revision")
		}
	})
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "保活配置已变化，未写入；请先读取最新保活配置"})
		return
	}
	if errors.Is(err, config.ErrNetworkEditUnsupported) {
		s.writeJSON(w, 409, map[string]any{"detail": err.Error()})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "无法保存保活配置"})
		return
	}

	s.writeJSON(w, 200, payload)
}

func cookieKeepaliveEnvOverrides() map[string]string {
	overrides := map[string]string{}
	for field, name := range map[string]string{
		"enabled":             "AISTUDIO_COOKIE_KEEPALIVE_ENABLED",
		"interval_minutes":    "AISTUDIO_COOKIE_KEEPALIVE_INTERVAL_MINUTES",
		"allow_direct_rotate": "AISTUDIO_COOKIE_KEEPALIVE_ALLOW_DIRECT_ROTATE",
	} {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			overrides[field] = name
		}
	}
	return overrides
}

func (s *Server) handleCookieKeepalive(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		var payload map[string]any
		s.withLiveConfig(func() {
			snap := config.Read()
			cfg := snap.CookieKeepalive()
			payload = s.protectRevision(r, map[string]any{
				"enabled":             cfg.Enabled,
				"interval_minutes":    cfg.IntervalMinutes,
				"allow_direct_rotate": cfg.AllowDirectRotate,
				"yaml_revision":       snap.Revision,
				"env_overrides":       cookieKeepaliveEnvOverrides(),
			}, "yaml_revision")
		})
		s.writeJSON(w, 200, payload)
		return
	}
	if !s.requireJSONMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		Enabled           *bool   `json:"enabled"`
		IntervalMinutes   *int    `json:"interval_minutes"`
		AllowDirectRotate *bool   `json:"allow_direct_rotate"`
		BaseRevision      *string `json:"base_revision"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	if body.IntervalMinutes != nil && (*body.IntervalMinutes < 1 || *body.IntervalMinutes > 1440) {
		s.writeJSON(w, 400, map[string]any{"detail": "续期间隔必须在 1–1440 分钟之间"})
		return
	}
	var (
		cfg config.CookieKeepaliveSettings
		rev string
		err error
	)
	s.withLiveConfig(func() {
		cfg, rev, err = config.UpdateCookieKeepalive(body.Enabled, body.IntervalMinutes, body.AllowDirectRotate, body.BaseRevision)
	})
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "Cookie 保活配置已变化，未写入；请先刷新最新配置"})
		return
	}
	if errors.Is(err, config.ErrNetworkEditUnsupported) {
		s.writeJSON(w, 409, map[string]any{"detail": logging.RedactText(err.Error())})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": logging.RedactText(err.Error())})
		return
	}
	if s.Keepalive != nil {
		s.Keepalive.NotifyConfigChanged()
	}
	s.writeJSON(w, 200, s.protectRevision(r, map[string]any{
		"ok":                  true,
		"enabled":             cfg.Enabled,
		"interval_minutes":    cfg.IntervalMinutes,
		"allow_direct_rotate": cfg.AllowDirectRotate,
		"yaml_revision":       rev,
		"env_overrides":       cookieKeepaliveEnvOverrides(),
	}, "yaml_revision"))
}

func (s *Server) handleAPIKeys(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api-keys")
	path = strings.TrimPrefix(path, "/")
	switch {
	case path == "" && r.Method == http.MethodGet:
		items := config.APIKeyItems()
		out := make([]map[string]any, 0, len(items))
		isAdmin := s.isAdminPasswordSession(r)
		for _, item := range items {
			entry := map[string]any{
				"id": hashKey(item.Key), "name": item.Name,
				"created_at": item.CreatedAt, "source": "config", "masked": !isAdmin,
			}
			if item.CreatedByIP != "" {
				entry["created_by_ip"] = item.CreatedByIP
			}
			if isAdmin {
				entry["key"] = item.Key
			} else {
				entry["key"] = maskAPIKey(item.Key)
			}
			out = append(out, entry)
		}
		for key := range s.Settings.APIKeys {
			out = append(out, map[string]any{
				"id": hashKey(key), "name": "API Key", "key": maskAPIKey(key), "created_at": "", "source": "env", "masked": true,
			})
		}
		s.writeJSON(w, 200, out)
	case path == "" && r.Method == http.MethodPost:
		var body struct {
			Name string  `json:"name"`
			Key  *string `json:"key"`
		}
		if err := decodeBody(r, &body); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
			return
		}
		key := ""
		if body.Key != nil && strings.TrimSpace(*body.Key) != "" {
			key = strings.TrimSpace(*body.Key)
		} else {
			key = "sk-aistudio-" + randomHex(16)
		}
		if _, existsEnv := s.Settings.APIKeys[key]; existsEnv {
			s.writeJSON(w, 409, map[string]any{"detail": "该 API Key 已存在于环境变量中"})
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" {
			name = "API Key"
		}
		created := time.Now().UTC().Format("2006-01-02 15:04:05")
		createdByIP := clientIP(r)
		err := config.Update(func(doc map[string]any) error {
			raw, _ := doc["api_keys"].([]any)
			for _, item := range raw {
				parsed, ok := config.ParseAPIKeyItem(item)
				if ok && parsed.Key == key {
					return errDuplicateKey
				}
			}
			entry := map[string]any{"name": name, "key": key, "created_at": created}
			if createdByIP != "" {
				entry["created_by_ip"] = createdByIP
			}
			raw = append(raw, entry)
			doc["api_keys"] = raw
			return nil
		})
		if errors.Is(err, errDuplicateKey) {
			s.writeJSON(w, 409, map[string]any{"detail": "该 API Key 已存在"})
			return
		}
		if err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
			return
		}
		resp := map[string]any{
			"id": hashKey(key), "name": name, "key": key,
			"created_at": created, "source": "config", "masked": false,
		}
		if createdByIP != "" {
			resp["created_by_ip"] = createdByIP
		}
		s.writeJSON(w, 200, resp)
	case path != "" && r.Method == http.MethodDelete:
		selector := path
		err := config.Update(func(doc map[string]any) error {
			raw, _ := doc["api_keys"].([]any)
			var kept []any
			deleted := false
			for _, item := range raw {
				parsed, valid := config.ParseAPIKeyItem(item)
				if valid && (parsed.Key == selector || hashKey(parsed.Key) == selector) {
					deleted = true
					continue
				}
				kept = append(kept, item)
			}
			if !deleted {
				return errKeyNotFound
			}
			if kept == nil {
				kept = []any{}
			}
			doc["api_keys"] = kept
			return nil
		})
		if errors.Is(err, errKeyNotFound) {
			s.writeJSON(w, 404, map[string]any{"detail": "未找到该 API Key"})
			return
		}
		if err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
			return
		}
		s.writeJSON(w, 200, map[string]any{"ok": true})
	case path != "" && r.Method == http.MethodPut:
		var body struct {
			Name string `json:"name"`
		}
		if err := decodeBody(r, &body); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" {
			name = "API Key"
		}
		var updatedKey, updatedCreated, updatedCreatedByIP string
		err := config.Update(func(doc map[string]any) error {
			raw, _ := doc["api_keys"].([]any)
			found := false
			for i, item := range raw {
				entry, valid := config.ParseAPIKeyItem(item)
				if !valid || (entry.Key != path && hashKey(entry.Key) != path) {
					continue
				}
				updatedKey = entry.Key
				updatedCreated = entry.CreatedAt
				updatedCreatedByIP = entry.CreatedByIP
				found = true
				if x, ok := item.(map[string]any); ok {
					x["name"] = name
					if entry.CreatedByIP != "" {
						x["created_by_ip"] = entry.CreatedByIP
					}
				} else {
					next := map[string]any{"name": name, "key": entry.Key}
					if entry.CreatedAt != "" {
						next["created_at"] = entry.CreatedAt
					}
					if entry.CreatedByIP != "" {
						next["created_by_ip"] = entry.CreatedByIP
					}
					raw[i] = next
				}
			}
			if !found {
				return errKeyNotFound
			}
			doc["api_keys"] = raw
			return nil
		})
		if errors.Is(err, errKeyNotFound) {
			s.writeJSON(w, 404, map[string]any{"detail": "未找到该 API Key"})
			return
		}
		if err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
			return
		}
		isAdmin := s.isAdminPasswordSession(r)
		displayKey := maskAPIKey(updatedKey)
		if isAdmin {
			displayKey = updatedKey
		}
		resp := map[string]any{
			"id": hashKey(updatedKey), "name": name, "key": displayKey,
			"created_at": updatedCreated, "source": "config", "masked": !isAdmin,
		}
		if updatedCreatedByIP != "" {
			resp["created_by_ip"] = updatedCreatedByIP
		}
		s.writeJSON(w, 200, resp)
	default:
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
	}
}

func (s *Server) handleProxiesGlobal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	var body struct {
		ProxyURL string `json:"proxy_url"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	proxy := strings.TrimSpace(body.ProxyURL)
	if proxy != "" && !validProxy(proxy) {
		s.writeJSON(w, 400, map[string]any{"detail": "代理地址无效"})
		return
	}
	var err error
	s.withLiveConfig(func() {
		_, err = config.EditNetwork(nil, map[string]any{"proxy_url": proxy})
		if err == nil {
			s.applyProxy(proxy)
		}
	})
	if errors.Is(err, config.ErrNetworkEditUnsupported) {
		s.writeJSON(w, 409, map[string]any{"detail": err.Error()})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
		return
	}
	s.writeJSON(w, 200, map[string]any{
		"ok": true, "global_proxy": logging.RedactText(proxy),
		"note": "当前进程立即生效；重启时环境变量代理配置优先。",
	})
}
