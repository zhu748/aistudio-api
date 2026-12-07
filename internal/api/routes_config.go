package api

import (
	"errors"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
	"aistudioapi/internal/gateway"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/modeldefs"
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
	case path == "/config/thinking-levels":
		s.handleThinkingLevels(w, r)
	case path == "/config/keepalive":
		s.handleKeepalive(w, r)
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
		out, _ := yaml.Marshal(maskConfig(snapshot.Document))
		yamlText = string(out)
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
		"debug_env_active":       config.DebugEnabled(),
		"dump_to_file":           loggingSettings.DumpToFile,
		"dump_dir":               loggingSettings.DumpDir,
		"upstream_snapshot_keep": loggingSettings.UpstreamSnapshotKeep,
	})
}

func maskAPIKeyEntry(item any) any {
	switch entry := item.(type) {
	case string:
		return maskAPIKey(entry)
	case map[string]any:
		masked := map[string]any{}
		for k, v := range entry {
			masked[k] = v
		}
		if key, ok := entry["key"].(string); ok {
			masked["key"] = maskAPIKey(key)
		}
		return masked
	default:
		return item
	}
}

func maskConfig(doc map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range doc {
		out[k] = v
	}
	switch keys := out["api_keys"].(type) {
	case []any:
		masked := make([]any, len(keys))
		for i, item := range keys {
			masked[i] = maskAPIKeyEntry(item)
		}
		out["api_keys"] = masked
	case string, map[string]any:
		out["api_keys"] = maskAPIKeyEntry(keys)
	}
	if network, ok := out["network"].(map[string]any); ok {
		masked := make(map[string]any, len(network))
		for k, v := range network {
			masked[k] = v
		}
		if proxy, ok := network["proxy_url"].(string); ok {
			masked["proxy_url"] = logging.RedactText(proxy)
		}
		out["network"] = masked
	}
	return out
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
		if proxy, ok := network["proxy_url"].(string); ok && strings.Contains(proxy, "***") {
			return true
		}
	}
	return false
}

// configApplyMu serializes settings that also update a live service.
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
	doc, err := config.ParseYAML([]byte(*body.YAMLContent))
	if err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "YAML 解析失败: " + err.Error()})
		return
	}
	if !s.isAdminPasswordSession(r) && yamlContainsMaskedSecret(doc) {
		s.writeJSON(w, 400, map[string]any{"detail": "检测到已脱敏的凭据占位符（***），请先设置管理密码并以管理会话编辑原始配置"})
		return
	}
	after, _ := doc["network"].(map[string]any)
	newProxy, _ := after["proxy_url"].(string)
	newProxy = strings.TrimSpace(newProxy)
	if newProxy != "" && !validProxy(newProxy) {
		s.writeJSON(w, 400, map[string]any{"detail": "代理地址无效"})
		return
	}

	s.configApplyMu.Lock()
	defer s.configApplyMu.Unlock()
	before := config.NetworkSettings()
	rev, err := config.UpdateRawYAML(*body.YAMLContent, body.BaseRevision)
	if errors.Is(err, config.ErrConfigConflict) {
		s.writeJSON(w, 409, map[string]any{"detail": "服务器配置已变化，未写入；请先复制草稿并载入最新配置"})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败: " + err.Error()})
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
	s.writeJSON(w, 200, map[string]any{"ok": true, "message": "配置已保存并重载", "yaml_revision": rev})
}

func reconnectPayload(snapshot config.Snapshot) map[string]any {
	network, _ := snapshot.Document["network"].(map[string]any)
	value, source := config.DisconnectGrace(network)
	var baseRev any
	if snapshot.Revision != "" {
		baseRev = snapshot.Revision
	}
	return map[string]any{"disconnect_grace_seconds": value, "source": source, "base_revision": baseRev}
}

func (s *Server) handleReconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.writeJSON(w, 200, reconnectPayload(config.Read()))
		return
	}
	if r.Method != http.MethodPut {
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	var body struct {
		DisconnectGraceSeconds *int    `json:"disconnect_grace_seconds"`
		BaseRevision           *string `json:"base_revision"`
	}
	if err := decodeBody(r, &body); err != nil || body.DisconnectGraceSeconds == nil ||
		*body.DisconnectGraceSeconds < 0 || *body.DisconnectGraceSeconds > 120 {
		s.writeJSON(w, 400, map[string]any{"detail": "disconnect_grace_seconds must be 0-120"})
		return
	}
	saved, err := config.EditNetwork(body.BaseRevision, map[string]any{"disconnect_grace_seconds": *body.DisconnectGraceSeconds})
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
	s.writeJSON(w, 200, reconnectPayload(saved))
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
	s.configApplyMu.Lock()
	defer s.configApplyMu.Unlock()
	settings, err := config.UpdateLogging(body.Level, body.DumpRequests, body.DumpToFile, body.DumpDir, body.UpstreamSnapshotKeep)
	if err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
		return
	}
	s.applyLogging(settings)
	s.writeJSON(w, 200, map[string]any{
		"ok": true, "log_level": settings.Level, "dump_requests": settings.DumpRequests,
		"debug_env_active": config.DebugEnabled(),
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
			available = append(available, map[string]any{"id": id, "displayName": display})
		}
	}
	return map[string]any{
		"enabled":          atCfg.Enabled,
		"tool_name":        atCfg.ToolName,
		"variants":         map[string]any{"enabled": atCfg.Variants, "models": variantModels},
		"available_models": available,
		"yaml_revision":    snapshot.Revision,
	}
}

func (s *Server) handleAntiTruncation(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.writeJSON(w, 200, s.buildAntiTruncationPayload(config.Read()))
		return
	}
	if r.Method != http.MethodPut {
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	var body struct {
		Enabled         *bool    `json:"enabled"`
		ToolName        *string  `json:"tool_name"`
		VariantsEnabled *bool    `json:"variants_enabled"`
		Models          []string `json:"models"`
		BaseRevision    *string  `json:"base_revision"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	saved, err := config.Edit(body.BaseRevision, func(doc map[string]any) error {
		at, _ := doc["anti_truncation"].(map[string]any)
		if at == nil {
			at = map[string]any{}
		}
		if body.Enabled != nil {
			at["enabled"] = *body.Enabled
		}
		if body.ToolName != nil {
			at["tool_name"] = strings.TrimSpace(*body.ToolName)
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
	s.writeJSON(w, 200, resp)
}

func thinkingLevelName(v any) string {
	switch x := v.(type) {
	case int:
		return wire.ThinkingLevel(x).Name()
	case int64:
		return wire.ThinkingLevel(x).Name()
	case float64:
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
		case "LOW", "MEDIUM", "HIGH", "MINIMAL", "VERY_HIGH", "EXTRA_HIGH":
			return upper
		case "VERYHIGH":
			return "VERY_HIGH"
		case "EXTRAHIGH", "MAX", "XHIGH":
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
		if len(tc) > wire.ThinkingLevelSlot && tc[wire.ThinkingLevelSlot] != nil {
			return thinkingLevelName(tc[wire.ThinkingLevelSlot])
		}
	}
	return ""
}

func extractThinkingIntLevels(raw any) []int {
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
	}
	sort.Ints(out)
	return out
}

func entryThinkingLevelAndLock(entry map[string]any) (string, bool, bool) {
	if entry == nil {
		return "", false, false
	}
	levelName := ""
	if gc, ok := entry["generation_config_defaults"].(map[string]any); ok {
		levelName = extractThinkingConfigLevel(gc["thinking_config"])
	}
	locked := false
	lockSet := false
	if rawLocks, hasLocks := entry["lock_generation_config_indexes"]; hasLocks && rawLocks != nil {
		switch locks := rawLocks.(type) {
		case []any:
			lockSet = true
			for _, x := range locks {
				if intFromAny(x) == wire.GCThinkingConfig {
					locked = true
					break
				}
			}
		case []int:
			lockSet = true
			for _, n := range locks {
				if n == wire.GCThinkingConfig {
					locked = true
					break
				}
			}
		}
	}
	return levelName, locked, lockSet
}

func (s *Server) buildThinkingLevelsPayload(snapshot config.Snapshot) map[string]any {
	doc := snapshot.Document
	md, _ := doc["model_defaults"].(map[string]any)
	rawModels, _ := md["models"].(map[string]any)
	known := map[string]bool{}
	models := make([]map[string]any, 0)
	if s.Discovery != nil {
		for _, m := range s.Discovery.Models() {
			id, _ := m["id"].(string)
			normID := modeldefs.NormalizeModelName(id)
			known[normID] = true
			display, _ := m["displayName"].(string)
			levels := extractThinkingIntLevels(m["thinkingLevels"])
			var defaultLevel any
			if m["defaultThinkingLevel"] != nil {
				defaultLevel = m["defaultThinkingLevel"]
			}
			// Explicit model-level override in config.yaml
			var modelEntry map[string]any
			if rawModels != nil {
				if e, ok := rawModels[normID].(map[string]any); ok {
					modelEntry = e
				} else if e, ok := rawModels[id].(map[string]any); ok {
					modelEntry = e
				}
			}
			explicitLevel, explicitLock, explicitLockSet := entryThinkingLevelAndLock(modelEntry)

			// Effective merged config via modeldefs
			resolved := modeldefs.ResolveDefaultsFrom(snapshot, id)
			effLevel := ""
			if resolved.GenerationConfigDefaults != nil {
				effLevel = extractThinkingConfigLevel(resolved.GenerationConfigDefaults["thinking_config"])
			}
			effLocked := false
			for _, idx := range resolved.LockGenerationConfigIndexes {
				if idx == wire.GCThinkingConfig {
					effLocked = true
					break
				}
			}
			source := "default"
			if explicitLevel != "" {
				source = "model"
			} else if effLevel != "" {
				source = "profile"
			}
			var levelVal any
			if explicitLevel != "" {
				levelVal = explicitLevel
			}
			var lockedVal any
			if explicitLockSet {
				lockedVal = explicitLock
			}
			var effLevelVal any
			if effLevel != "" {
				effLevelVal = effLevel
			}
			isImage, _ := m["is_image_model"].(bool)
			isVideo, _ := m["is_video_model"].(bool)
			isAudio, _ := m["is_audio_model"].(bool)
			models = append(models, map[string]any{
				"id":              id,
				"displayName":     display,
				"supportedLevels": levels,
				"defaultLevel":    defaultLevel,
				"level":           levelVal,
				"locked":          lockedVal,
				"effectiveLevel":  effLevelVal,
				"effectiveLocked": effLocked,
				"source":          source,
				"isImageModel":    isImage,
				"isVideoModel":    isVideo,
				"isAudioModel":    isAudio,
			})
		}
	}
	unlisted := []string{}
	for k := range rawModels {
		norm := modeldefs.NormalizeModelName(k)
		if !known[norm] {
			unlisted = append(unlisted, norm)
		}
	}
	sort.Strings(unlisted)
	return map[string]any{"models": models, "unlisted": unlisted}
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
	if r.Method != http.MethodPut {
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	var body struct {
		Models []map[string]any `json:"models"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	supportedByModel := map[string]map[string]bool{}
	if s.Discovery != nil {
		for _, m := range s.Discovery.Models() {
			id, _ := m["id"].(string)
			normID := modeldefs.NormalizeModelName(id)
			if normID == "" {
				continue
			}
			ints := extractThinkingIntLevels(m["thinkingLevels"])
			if len(ints) == 0 {
				continue
			}
			set := map[string]bool{}
			for _, lv := range ints {
				if name := thinkingLevelName(lv); name != "" {
					set[name] = true
				}
			}
			if len(set) > 0 {
				supportedByModel[normID] = set
			}
		}
	}
	type validatedItem struct {
		key      string
		hasLevel bool
		clearLvl bool
		level    string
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
		v := validatedItem{key: key}
		if rawLevel, hasLevel := item["level"]; hasLevel {
			v.hasLevel = true
			if rawLevel == nil || strings.TrimSpace(thinkingLevelName(rawLevel)) == "" {
				v.clearLvl = true
			} else {
				name := thinkingLevelName(rawLevel)
				switch name {
				case "MINIMAL", "LOW", "MEDIUM", "HIGH", "VERY_HIGH", "EXTRA_HIGH":
				default:
					s.writeJSON(w, 400, map[string]any{"detail": "模型 " + model + " 的思考档位不合法: " + name})
					return
				}
				if sup := supportedByModel[key]; len(sup) > 0 && !sup[name] {
					s.writeJSON(w, 400, map[string]any{"detail": "模型 " + model + " 不支持思考档位 " + name})
					return
				}
				v.level = name
			}
		}
		if locked, hasLocked := item["locked"]; hasLocked && locked != nil {
			b, ok := locked.(bool)
			if !ok {
				s.writeJSON(w, 400, map[string]any{"detail": "locked 必须为布尔值或 null"})
				return
			}
			v.hasLock = true
			v.locked = b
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
		for _, item := range validated {
			key := item.key
			entry, _ := models[key].(map[string]any)
			if entry == nil {
				entry = map[string]any{}
			}
			if item.hasLevel {
				gc, _ := entry["generation_config_defaults"].(map[string]any)
				if item.clearLvl {
					if gc != nil {
						if tc, ok := gc["thinking_config"].(map[string]any); ok {
							delete(tc, "level")
							delete(tc, "thinking_level")
							delete(tc, "thinkingLevel")
							if len(tc) == 0 {
								delete(gc, "thinking_config")
							}
						} else {
							delete(gc, "thinking_config")
						}
						if len(gc) == 0 {
							delete(entry, "generation_config_defaults")
						}
					}
				} else {
					if gc == nil {
						gc = map[string]any{}
					}
					tc, _ := gc["thinking_config"].(map[string]any)
					if tc == nil {
						tc = map[string]any{}
					}
					tc["level"] = item.level
					gc["thinking_config"] = tc
					entry["generation_config_defaults"] = gc
				}
			}
			if item.hasLock {
				var locks []any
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
					found := false
					for _, x := range locks {
						if intFromAny(x) == wire.GCThinkingConfig {
							found = true
						}
					}
					if !found {
						locks = append(locks, wire.GCThinkingConfig)
					}
					entry["lock_generation_config_indexes"] = locks
				} else {
					kept := make([]any, 0, len(locks))
					for _, x := range locks {
						if intFromAny(x) != wire.GCThinkingConfig {
							kept = append(kept, x)
						}
					}
					// Store explicit [] even when empty so profile-level thinking locks are unlocked.
					entry["lock_generation_config_indexes"] = kept
				}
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

func (s *Server) keepalivePayload(snapshot config.Snapshot) map[string]any {
	network, _ := snapshot.Document["network"].(map[string]any)
	stored := config.KeepaliveFromYAML(network)
	s.mu.Lock()
	urlVal := s.Settings.KeepaliveURL
	intervalVal := s.Settings.KeepaliveInterval
	allowPrivate := s.Settings.KeepaliveAllowPrivate
	override := s.keepaliveOverride
	s.mu.Unlock()
	return map[string]any{
		"url": urlVal, "interval": intervalVal, "allow_private": allowPrivate,
		"yaml_revision": snapshot.Revision,
		"yaml_url":      stored.URL, "yaml_interval": stored.Interval, "yaml_allow_private": stored.AllowPrivate,
		"running": urlVal != "", "env_overrides": keepaliveEnvOverrides(), "runtime_override_active": override,
	}
}

func (s *Server) handleKeepalive(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.configApplyMu.Lock()
		payload := s.keepalivePayload(config.Read())
		s.configApplyMu.Unlock()
		s.writeJSON(w, 200, payload)
		return
	}
	if r.Method != http.MethodPut {
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	var body struct {
		URL          string  `json:"url"`
		Interval     int     `json:"interval"`
		AllowPrivate bool    `json:"allow_private"`
		BaseRevision *string `json:"base_revision"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	if body.Interval < 5 || body.Interval > 86400 {
		s.writeJSON(w, 400, map[string]any{"detail": "interval must be between 5 and 86400 seconds"})
		return
	}
	body.URL = strings.TrimSpace(body.URL)
	if body.URL != "" {
		if _, ok := config.ValidateKeepaliveURL(body.URL, body.AllowPrivate); !ok {
			s.writeJSON(w, 400, map[string]any{"detail": "保活 URL 无效或指向禁止访问的内网/元数据地址"})
			return
		}
	}
	s.configApplyMu.Lock()
	defer s.configApplyMu.Unlock()
	saved, err := config.EditNetwork(body.BaseRevision, map[string]any{
		"keepalive_url": body.URL, "keepalive_interval": body.Interval, "keepalive_allow_private": body.AllowPrivate,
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

	s.applyKeepalive(config.KeepaliveSettings{URL: body.URL, Interval: body.Interval, AllowPrivate: body.AllowPrivate}, true)
	s.writeJSON(w, 200, s.keepalivePayload(saved))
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
		err := config.Update(func(doc map[string]any) error {
			raw, _ := doc["api_keys"].([]any)
			for _, item := range raw {
				existing := ""
				switch x := item.(type) {
				case map[string]any:
					existing, _ = x["key"].(string)
				case string:
					existing = x
				}
				if strings.TrimSpace(existing) == key {
					return errDuplicateKey
				}
			}
			raw = append(raw, map[string]any{"name": name, "key": key, "created_at": created})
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
		s.writeJSON(w, 200, map[string]any{
			"id": hashKey(key), "name": name, "key": key,
			"created_at": created, "source": "config", "masked": false,
		})
	case path != "" && r.Method == http.MethodDelete:
		selector := path
		err := config.Update(func(doc map[string]any) error {
			raw, _ := doc["api_keys"].([]any)
			var kept []any
			deleted := false
			for _, item := range raw {
				key := ""
				switch x := item.(type) {
				case map[string]any:
					key, _ = x["key"].(string)
				case string:
					key = x
				}
				if key == selector || hashKey(key) == selector {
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
		var updatedKey, updatedCreated string
		err := config.Update(func(doc map[string]any) error {
			raw, _ := doc["api_keys"].([]any)
			found := false
			for i, item := range raw {
				switch x := item.(type) {
				case map[string]any:
					key, _ := x["key"].(string)
					if key == path || hashKey(key) == path {
						x["name"] = name
						updatedKey = key
						updatedCreated, _ = x["created_at"].(string)
						found = true
					}
				case string:
					if x == path || hashKey(x) == path {
						raw[i] = map[string]any{"name": name, "key": x}
						updatedKey = x
						found = true
					}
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
		s.writeJSON(w, 200, map[string]any{
			"id": hashKey(updatedKey), "name": name, "key": displayKey,
			"created_at": updatedCreated, "source": "config", "masked": !isAdmin,
		})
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
	s.configApplyMu.Lock()
	defer s.configApplyMu.Unlock()
	_, err := config.EditNetwork(nil, map[string]any{"proxy_url": proxy})
	if errors.Is(err, config.ErrNetworkEditUnsupported) {
		s.writeJSON(w, 409, map[string]any{"detail": err.Error()})
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "写入配置文件失败"})
		return
	}
	s.applyProxy(proxy)
	s.writeJSON(w, 200, map[string]any{
		"ok": true, "global_proxy": logging.RedactText(proxy),
		"note": "当前进程立即生效；重启时环境变量代理配置优先。",
	})
}
