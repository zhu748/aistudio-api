package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/logging"
)

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	path := r.URL.Path
	path = strings.TrimPrefix(path, "/api/accounts")
	path = strings.TrimPrefix(path, "/accounts")
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		if r.Method == http.MethodGet {
			revealProxy := s.isAdminPasswordSession(r)
			out := accounts.ProjectList(s.Store, func(m accounts.Meta) accountView {
				return accountResponse(m, revealProxy)
			})
			s.writeJSON(w, 200, out)
			return
		}
		s.writeJSON(w, 405, map[string]any{"message": "Method not allowed"})
		return
	}
	// An action is a subpath after the ID, not an ID named "preview" or "apply".
	presetID, presetAction, _ := strings.Cut(strings.TrimPrefix(path, "/presets/"), "/")
	switch {
	case path == "/active":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		active, revision, ok := s.Store.ActiveSelection()
		if !ok {
			s.writeJSON(w, 404, map[string]any{"detail": "没有活跃账号"})
			return
		}
		s.writeJSON(w, 200, struct {
			accountView
			ActiveRevision string `json:"active_revision"`
		}{accountResponse(active, s.isAdminPasswordSession(r)), revision})
	case path == "/keepalive":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		if s.Keepalive == nil {
			s.writeJSON(w, 200, accounts.KeepaliveSnapshot{
				Errors:   []accounts.KeepaliveErrorEntry{},
				Accounts: map[string]accounts.KeepaliveAccountState{},
				Rows:     []accounts.KeepaliveRow{},
				Config:   config.CookieKeepalive(),
			})
			return
		}
		s.writeJSON(w, 200, s.Keepalive.Snapshot())
	case path == "/keepalive/run":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		if s.Keepalive == nil {
			s.writeJSON(w, 503, map[string]any{"detail": "Cookie 保活服务未启用"})
			return
		}
		var body struct {
			AccountID string   `json:"account_id"`
			OnlyIDs   []string `json:"only_ids"`
			Force     bool     `json:"force"`
		}
		if r.Body != nil && r.ContentLength != 0 {
			if err := decodeBody(r, &body); err != nil {
				s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
				return
			}
		}
		if id := strings.TrimSpace(body.AccountID); id != "" {
			if !accounts.IsValidAccountID(id) {
				s.writeJSON(w, 400, map[string]any{"detail": "invalid account_id"})
				return
			}
			res := s.Keepalive.RefreshAccount(r.Context(), id, "manual", true)
			s.writeJSON(w, 200, res)
			return
		}
		res := s.Keepalive.RefreshAll(r.Context(), "manual", body.OnlyIDs, body.Force)
		s.writeJSON(w, 200, res)
	case path == "/groups/list":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.writeJSON(w, 200, s.Store.Groups())
	case strings.HasPrefix(path, "/groups/") && strings.HasSuffix(path, "/toggle"):
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		group := strings.TrimSuffix(strings.TrimPrefix(path, "/groups/"), "/toggle")
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decodeBody(r, &body); err != nil || body.Enabled == nil {
			s.writeJSON(w, 400, map[string]any{"detail": "enabled is required"})
			return
		}
		count, err := s.Store.ToggleGroup(group, *body.Enabled)
		if err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": err.Error()})
			return
		}
		s.syncActiveSession()
		s.writeJSON(w, 200, map[string]any{"ok": true, "count": count, "group": group, "enabled": *body.Enabled})
	case path == "/presets/list":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		presets := s.Store.Presets()
		// The store normalizes all three selectors to arrays on load/save.
		// Only list reads include the transient confirmation, never receipts.
		out := make([]struct {
			*accounts.Preset
			DeleteRevision string `json:"delete_revision,omitempty"`
		}, len(presets))
		for i := range presets {
			out[i].Preset = &presets[i]
			out[i].DeleteRevision = presets[i].DeleteRevision()
		}
		s.writeJSON(w, 200, out)
	case path == "/presets":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		// Copy only client-owned attributes. A create is never an upsert of
		// another ID (e.g. when duplicating a documented response object).
		var body struct {
			Name         *string  `json:"name"`
			Description  string   `json:"description"`
			Action       string   `json:"action"`
			AccountIDs   []string `json:"account_ids"`
			TargetTiers  []string `json:"target_tiers"`
			TargetGroups []string `json:"target_groups"`
		}
		if err := decodeBody(r, &body); err != nil || body.Name == nil {
			s.writeJSON(w, 400, map[string]any{"detail": "name is required"})
			return
		}
		p := accounts.Preset{Name: strings.TrimSpace(*body.Name), Description: strings.TrimSpace(body.Description), Action: body.Action,
			AccountIDs: body.AccountIDs, TargetTiers: body.TargetTiers, TargetGroups: body.TargetGroups}
		if p.Name == "" {
			p.Name = "自定义方案"
		}
		saved, err := s.Store.CreateOrUpdatePreset(p)
		if err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": err.Error()})
			return
		}
		s.writeJSON(w, 200, saved)
	case path == "/presets/snapshot" || path == "/presets/snapshot/checked" || path == "/presets/snapshot/once":
		s.createAccountSnapshot(w, r, path)
	case presetID != "" && presetAction == "preview":
		s.previewAccountPreset(w, r, presetID)
	case presetID != "" && presetAction == "apply/checked":
		s.applyAccountPresetChecked(w, r, presetID)
	case presetID != "" && presetAction == "delete/checked":
		s.deleteAccountPresetChecked(w, r, presetID)
	case presetID != "" && presetAction == "apply":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		id := presetID
		preset, _ := s.Store.GetPreset(id)
		enabled, disabled, err := s.Store.ApplyPreset(id)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, accounts.ErrPresetNotFound) {
				status = http.StatusNotFound
			}
			s.writeJSON(w, status, map[string]any{"detail": err.Error()})
			return
		}
		s.writeAppliedAccountPreset(w, id, preset.Name, enabled, disabled)
	case strings.HasPrefix(path, "/presets/"):
		id := strings.TrimPrefix(path, "/presets/")
		if r.Method == http.MethodDelete {
			if err := s.Store.DeletePreset(id); err != nil {
				s.writeJSON(w, 404, map[string]any{"detail": err.Error()})
				return
			}
			s.writeJSON(w, 200, map[string]any{"ok": true})
			return
		}
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
	case path == "/delete/checked":
		s.deleteAccountChecked(w, r)
	case path == "/toggle/checked":
		s.toggleAccountChecked(w, r)
	case path == "/profile/checked":
		s.editAccountProfileChecked(w, r)
	case path == "/activate/checked":
		s.activateAccountChecked(w, r)
	case path == "/move/checked":
		s.moveAccountChecked(w, r)
	case path == "/import-cookies":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.handleImportCookies(w, r)
	case path == "/probe-import":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.handleProbeImport(w, r)
	case path == "/import-bundle":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.handleImportBundle(w, r)
	case strings.HasPrefix(path, "/group/"):
		// Split escaped segments first so a slash in an imported ID remains data.
		escaped := strings.TrimSuffix(r.URL.EscapedPath(), "/")
		_, rest, ok := strings.Cut(escaped, "/group/")
		if !ok {
			s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
			return
		}
		s.handleGroupMembers(w, r, rest)
	default:
		s.handleAccountItem(w, r, strings.TrimPrefix(path, "/"))
	}
}

func (s *Server) createAccountSnapshot(w http.ResponseWriter, r *http.Request, path string) {
	checked := path != "/presets/snapshot"
	once := path == "/presets/snapshot/once"
	if r.Method != http.MethodPost {
		if checked {
			w.Header().Set("Allow", http.MethodPost)
		}
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	type input struct {
		Name        *string `json:"name"`
		Description string  `json:"description"`
	}
	type checkedInput struct {
		input
		ExpectedIDs []string `json:"expected_account_ids"`
	}
	var body struct {
		checkedInput
		RequestID string `json:"request_id"`
	}
	var err error
	// Each older route continues to ignore newer fields, even if malformed.
	switch {
	case once:
		err = decodeBody(r, &body)
	case checked:
		err = decodeBody(r, &body.checkedInput)
	default:
		err = decodeBody(r, &body.input)
	}
	if checked && errors.Is(err, ErrBodyTooLarge) {
		s.writeJSON(w, 413, map[string]any{"detail": "账号快照请求超过 1 MiB"})
		return
	}
	if err != nil || body.Name == nil {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	if checked && body.ExpectedIDs == nil {
		s.writeJSON(w, 400, map[string]any{"detail": "expected_account_ids must be an array"})
		return
	}
	name := strings.TrimSpace(*body.Name)
	if name == "" {
		name = "自定义快照方案"
	}
	var saved accounts.Preset
	description := strings.TrimSpace(body.Description)
	if once {
		saved, err = s.Store.CreateSnapshotPresetOnce(name, description, body.ExpectedIDs, body.RequestID)
	} else {
		saved, err = s.Store.CreateSnapshotPreset(name, description, body.ExpectedIDs)
	}
	switch {
	case err == nil:
		s.writeJSON(w, 200, saved)
	case errors.Is(err, accounts.ErrSnapshotConflict):
		s.writeJSON(w, 409, map[string]any{"code": "snapshot_conflict", "detail": err.Error()})
	case errors.Is(err, accounts.ErrSnapshotKeyConflict):
		s.writeJSON(w, 409, map[string]any{"code": "snapshot_request_conflict", "detail": err.Error()})
	case errors.Is(err, accounts.ErrSnapshotInvalidIDs), errors.Is(err, accounts.ErrSnapshotInvalidKey):
		s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
	default:
		s.writeJSON(w, 500, map[string]any{"detail": err.Error()})
	}
}

func (s *Server) previewAccountPreset(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.writeJSON(w, 405, map[string]string{"detail": "Method not allowed"})
		return
	}
	plan, err := s.Store.PreviewPresetApply(id)
	if err != nil {
		s.writePresetError(w, err)
		return
	}
	s.writeJSON(w, 200, plan)
}

func (s *Server) readPresetRevision(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !s.checkedAccountPost(w, r) {
		return "", false
	}
	var body struct {
		ExpectedRevision string `json:"expected_revision"`
	}
	err := decodeBodyLimit(r, &body, 1<<20)
	switch {
	case errors.Is(err, ErrBodyTooLarge):
		s.writeJSON(w, 413, map[string]string{"detail": "预设请求超过 1 MiB"})
	case err != nil:
		s.writeJSON(w, 400, map[string]string{"detail": "invalid request body"})
	default:
		return body.ExpectedRevision, true
	}
	return "", false
}

func (s *Server) deleteAccountPresetChecked(w http.ResponseWriter, r *http.Request, id string) {
	revision, ok := s.readPresetRevision(w, r)
	if !ok {
		return
	}
	if err := s.Store.DeletePresetChecked(id, revision); err != nil {
		s.writePresetError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]any{"ok": true, "preset_id": id, "revision": revision})
}

func (s *Server) applyAccountPresetChecked(w http.ResponseWriter, r *http.Request, id string) {
	revision, ok := s.readPresetRevision(w, r)
	if !ok {
		return
	}
	plan, err := s.Store.ApplyPresetChecked(id, revision)
	if err != nil {
		s.writePresetError(w, err)
		return
	}
	s.writeAppliedAccountPreset(w, plan.PresetID, plan.PresetName, plan.EnabledAccountIDs, plan.DisabledAccountIDs)
}

func (s *Server) writePresetError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, accounts.ErrPresetNotFound):
		s.writeJSON(w, 404, map[string]string{"code": "preset_not_found", "detail": err.Error()})
	case errors.Is(err, accounts.ErrPresetConflict):
		s.writeJSON(w, 409, map[string]string{"code": "preset_conflict", "detail": err.Error()})
	case errors.Is(err, accounts.ErrPresetNoTargets):
		s.writeJSON(w, 409, map[string]string{"code": "preset_no_targets", "detail": err.Error()})
	case errors.Is(err, accounts.ErrPresetDeleteConflict), errors.Is(err, accounts.ErrPresetSystem):
		s.writeJSON(w, 409, map[string]string{"code": "preset_delete_conflict", "detail": err.Error()})
	case errors.Is(err, accounts.ErrPresetInvalidRevision), errors.Is(err, accounts.ErrDeleteInvalidRevision):
		s.writeJSON(w, 400, map[string]string{"detail": err.Error()})
	default:
		s.writeJSON(w, 500, map[string]string{"detail": err.Error()})
	}
}

func (s *Server) writeAppliedAccountPreset(w http.ResponseWriter, id, name string, enabled, disabled []string) {
	s.syncActiveSession()
	if name == "" {
		name = id
	}
	s.writeJSON(w, 200, map[string]any{
		"ok": true, "preset_id": id, "preset_name": name,
		"enabled_count": len(enabled), "disabled_count": len(disabled),
		"enabled_account_ids": enabled, "disabled_account_ids": disabled,
	})
}

func (s *Server) syncActiveSession() {
	if s.Client != nil && s.Client.Session != nil {
		if err := s.Client.Session.SyncActiveAccount(s.Store, s.Settings.AuthFile); err != nil {
			logging.Warning("accounts", "failed to load active session: %v", err)
		}
	}
	if s.Discovery != nil {
		s.Discovery.InvalidateCache()
	}
}

func (s *Server) activateAccount(id string) (accounts.Meta, error) {
	return s.activateAccountIf(id, nil)
}

func (s *Server) activateAccountIf(id string, check *accounts.ActivationCheck) (accounts.Meta, error) {
	var meta accounts.Meta
	var err error
	if s.Client != nil && s.Client.Session != nil {
		meta, err = s.Client.Session.ActivateAccountIf(s.Store, id, check)
	} else {
		meta, err = s.Store.ActivateIf(id, check, nil)
	}
	if err == nil && s.Discovery != nil {
		s.Discovery.InvalidateCache()
	}
	return meta, err
}

func (s *Server) effectiveAccountProxy(meta accounts.Meta) string {
	if meta.ProxyURL != nil && strings.TrimSpace(*meta.ProxyURL) != "" {
		return strings.TrimSpace(*meta.ProxyURL)
	}
	return s.globalProxyURL()
}

// Keep the public projection explicit: the store also contains internal
// account fields. A typed slice avoids a map and key sorting per polled row.
type accountView struct {
	*accounts.FieldEdits
	EditInstance         string  `json:"edit_instance,omitempty"`
	ID                   string  `json:"id"`
	Name                 string  `json:"name"`
	Email                *string `json:"email"`
	CreatedAt            string  `json:"created_at"`
	LastUsed             *string `json:"last_used"`
	AuthUser             string  `json:"auth_user"`
	CookieID             string  `json:"cookie_id"`
	Tier                 string  `json:"tier"`
	Enabled              bool    `json:"enabled"`
	Group                string  `json:"group"`
	Notes                string  `json:"notes"`
	ProxyURL             *string `json:"proxy_url"`
	VerificationRequired bool    `json:"verification_required"`
	NameRevision         string  `json:"name_revision,omitempty"`
	NotesRevision        string  `json:"notes_revision,omitempty"`
	ProxyRevision        string  `json:"proxy_revision,omitempty"`
	DeleteRevision       string  `json:"delete_revision,omitempty"`
	GroupRevision        string  `json:"group_revision,omitempty"`
}

func accountResponse(m accounts.Meta, revealProxy bool) accountView {
	proxy := m.ProxyURL
	if proxy != nil && !revealProxy {
		masked := logging.RedactText(*proxy)
		proxy = &masked
	}
	return accountView{
		FieldEdits: m.FieldEdits(), EditInstance: m.EditInstance(),
		ID: m.ID, Name: m.Name, Email: m.Email, CreatedAt: m.CreatedAt, LastUsed: m.LastUsed,
		AuthUser: m.AuthUser, CookieID: accounts.EffectiveCookieGroupID(m), Tier: m.Tier,
		Enabled: m.Enabled, Group: m.Group, Notes: m.Notes, ProxyURL: proxy, VerificationRequired: m.VerificationRequired,
		NameRevision: largeTextRevision(m.Name), NotesRevision: largeTextRevision(m.Notes),
		ProxyRevision: accountProxyRevision(m), DeleteRevision: m.DeleteRevision(), GroupRevision: m.GroupRevision(),
	}
}

// The masked display is not an edit condition: two credentials on the same
// proxy can display identically. Bind the opaque, process-local tag to both
// the account and the raw value, without publishing a checksum of credentials.
func accountProxyRevision(m accounts.Meta) string {
	if m.ProxyURL == nil || strings.TrimSpace(*m.ProxyURL) == "" {
		return ""
	}
	return config.MaskedRevision("account-proxy:" + m.ID + "\x00" + *m.ProxyURL)
}

// Checked operations must use distinct paths. Older servers silently ignore
// unknown conditions on legacy profile, group, toggle and delete routes.
func (s *Server) checkedAccountPost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodPost {
		return true
	}
	w.Header().Set("Allow", http.MethodPost)
	s.writeJSON(w, 405, map[string]string{"detail": "Method not allowed"})
	return false
}

func (s *Server) activateAccountChecked(w http.ResponseWriter, r *http.Request) {
	if !s.checkedAccountPost(w, r) {
		return
	}
	var body struct {
		ID             string `json:"id"`
		Instance       string `json:"expected_instance"`
		ActiveRevision string `json:"expected_active_revision"`
	}
	if err := decodeBodyLimit(r, &body, 1<<20); errors.Is(err, ErrBodyTooLarge) {
		s.writeJSON(w, 413, map[string]string{"detail": "账号激活请求超过 1 MiB"})
		return
	} else if err != nil || !accounts.IsValidAccountID(body.ID) || !accounts.ValidProfileRevision(body.Instance) || !accounts.ValidProfileRevision(body.ActiveRevision) {
		s.writeJSON(w, 400, map[string]string{"detail": "invalid request body"})
		return
	}
	s.writeAccountActivation(w, r, body.ID, &accounts.ActivationCheck{Instance: body.Instance, ActiveRevision: body.ActiveRevision})
}

func (s *Server) writeAccountActivation(w http.ResponseWriter, r *http.Request, id string, check *accounts.ActivationCheck) {
	meta, err := s.activateAccountIf(id, check)
	if err != nil {
		switch {
		case errors.Is(err, accounts.ErrActivationConflict):
			s.writeJSON(w, 409, map[string]string{"code": "account_activation_conflict", "detail": err.Error()})
		case errors.Is(err, accounts.ErrAccountUnavailable):
			s.writeJSON(w, 400, map[string]string{"detail": err.Error()})
		case errors.Is(err, accounts.ErrAccountNotFound):
			s.writeJSON(w, 404, map[string]string{"detail": err.Error()})
		default:
			s.writeJSON(w, 500, map[string]string{"detail": "切换失败"})
		}
		return
	}
	if s.Rotator != nil {
		s.Rotator.ClearCooldownPreserveDrip(id, "")
	}
	if check == nil {
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
		return
	}
	s.writeJSON(w, 200, map[string]any{"ok": true, "id": meta.ID, "edit_instance": meta.EditInstance(), "previous_revision": check.ActiveRevision})
}

func (s *Server) moveAccountChecked(w http.ResponseWriter, r *http.Request) {
	if !s.checkedAccountPost(w, r) {
		return
	}
	var body struct {
		ID       string  `json:"id"`
		Group    *string `json:"group"`
		Revision string  `json:"expected_revision"`
	}
	if err := decodeBodyLimit(r, &body, 1<<20); errors.Is(err, ErrBodyTooLarge) {
		s.writeJSON(w, 413, map[string]string{"detail": "账号分组请求超过 1 MiB"})
		return
	} else if err != nil || !accounts.IsValidAccountID(body.ID) || !accounts.ValidProfileRevision(body.Revision) || body.Group == nil {
		s.writeJSON(w, 400, map[string]string{"detail": "invalid request body"})
		return
	}
	meta, err := s.Store.SetGroup(body.ID, *body.Group, nil, body.Revision)
	switch {
	case errors.Is(err, accounts.ErrGroupChanged), errors.Is(err, accounts.ErrAccountNotFound):
		s.writeJSON(w, 409, map[string]string{"code": "account_group_conflict", "detail": "账号或分组已变化，未移组。请重新核对。"})
	case err != nil:
		s.writeJSON(w, 500, map[string]string{"detail": "未能保存账号分组"})
	default:
		s.writeJSON(w, 200, map[string]any{"ok": true, "id": meta.ID, "revision": body.Revision, "group": meta.Group})
	}
}

func (s *Server) deleteAccountChecked(w http.ResponseWriter, r *http.Request) {
	if !s.checkedAccountPost(w, r) {
		return
	}
	var body struct {
		ID               string `json:"id"`
		ExpectedRevision string `json:"expected_revision"`
	}
	if err := decodeBodyLimit(r, &body, 1<<20); errors.Is(err, ErrBodyTooLarge) {
		s.writeJSON(w, 413, map[string]string{"detail": "删除子账号请求超过 1 MiB"})
		return
	} else if err != nil || !accounts.IsValidAccountID(body.ID) {
		s.writeJSON(w, 400, map[string]string{"detail": "invalid request body"})
		return
	}
	deleted, err := s.Store.DeleteChecked(body.ID, body.ExpectedRevision)
	switch {
	case errors.Is(err, accounts.ErrDeleteInvalidRevision):
		s.writeJSON(w, 400, map[string]string{"detail": err.Error()})
	case errors.Is(err, accounts.ErrDeleteConflict):
		s.writeJSON(w, 409, map[string]string{"code": "account_delete_conflict", "detail": err.Error()})
	case err != nil:
		s.writeJSON(w, 500, map[string]string{"detail": "未能保存账号列表"})
	default:
		if deleted {
			s.finishAccountDelete(body.ID)
		}
		s.writeJSON(w, 200, map[string]any{"ok": true, "id": body.ID, "revision": body.ExpectedRevision, "deleted": deleted})
	}
}

func (s *Server) finishAccountDelete(id string) {
	if s.Rotator != nil {
		s.Rotator.RemoveAccount(id)
	}
	s.syncActiveSession()
}

func (s *Server) toggleAccountChecked(w http.ResponseWriter, r *http.Request) {
	if !s.checkedAccountPost(w, r) {
		return
	}
	var body struct {
		ID              string `json:"id"`
		Enabled         *bool  `json:"enabled"`
		Revision        string `json:"expected_revision"`
		ExpectedEnabled *bool  `json:"expected_enabled"`
		ExpectedPending *bool  `json:"expected_verification_required"`
	}
	if err := decodeBodyLimit(r, &body, 1<<20); errors.Is(err, ErrBodyTooLarge) {
		s.writeJSON(w, 413, map[string]string{"detail": "账号启停请求超过 1 MiB"})
		return
	} else if err != nil || !accounts.IsValidAccountID(body.ID) || !accounts.ValidProfileRevision(body.Revision) ||
		body.Enabled == nil || body.ExpectedEnabled == nil || body.ExpectedPending == nil {
		s.writeJSON(w, 400, map[string]string{"detail": "invalid request body"})
		return
	}
	meta, changed, err := s.Store.EditIfChanged(body.ID, func(m *accounts.Meta) (bool, error) {
		// The displayed flags can come from a separate rotation read. Even
		// with a current list revision they must match the confirmed row.
		if m.DeleteRevision() != body.Revision || m.Enabled != *body.ExpectedEnabled || m.VerificationRequired != *body.ExpectedPending {
			return false, errAccountProfileChanged
		}
		return setAccountEnabled(m, *body.Enabled), nil
	})
	switch {
	case errors.Is(err, errAccountProfileChanged), errors.Is(err, accounts.ErrAccountNotFound):
		s.writeJSON(w, 409, map[string]string{"code": "account_toggle_conflict", "detail": "账号已变化，未更改启停状态。请重新核对。"})
	case err != nil:
		s.writeJSON(w, 500, map[string]string{"detail": "未能保存账号状态"})
	default:
		if changed {
			s.finishAccountToggle(meta)
		}
		s.writeJSON(w, 200, map[string]any{"ok": true, "id": meta.ID, "revision": body.Revision, "enabled": meta.Enabled})
	}
}

func setAccountEnabled(m *accounts.Meta, enabled bool) bool {
	changed := m.Enabled != enabled || enabled && m.VerificationRequired
	m.Enabled = enabled
	if enabled {
		m.VerificationRequired = false
	}
	return changed
}

func (s *Server) finishAccountToggle(meta accounts.Meta) {
	if !meta.Enabled && s.Rotator != nil && meta.ID == s.Store.ActiveID() {
		if next := s.Rotator.GetNextAccount("", meta.ID, meta.ID, nil, nil, false); next != nil && s.Rotator.IsAccountAvailable(next.ID, "") {
			_, _ = s.activateAccount(next.ID)
		}
	}
	s.syncActiveSession()
}

func (s *Server) handleAccountItem(w http.ResponseWriter, r *http.Request, rest string) {
	id, action, _ := strings.Cut(rest, "/")
	if strings.Contains(action, "/") {
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
		return
	}
	if !accounts.IsValidAccountID(id) {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid account id"})
		return
	}
	meta, ok := s.Store.Get(id)
	if !ok {
		s.writeJSON(w, 404, map[string]any{"detail": "账号不存在"})
		return
	}
	switch {
	case r.Method == http.MethodPatch:
		s.patchAccountProfile(w, r, id, action)
	case action == "" && r.Method == http.MethodDelete:
		if err := s.Store.Delete(id); err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": err.Error()})
			return
		}
		s.finishAccountDelete(id)
		s.writeJSON(w, 200, map[string]any{"ok": true})
	case action == "" && r.Method == http.MethodPut:
		var body struct {
			Name *string `json:"name"`
		}
		if err := decodeBody(r, &body); err != nil || body.Name == nil {
			s.writeJSON(w, 400, map[string]any{"detail": "name is required"})
			return
		}
		trimmedName := strings.TrimSpace(*body.Name)
		if trimmedName == "" {
			s.writeJSON(w, 400, map[string]any{"detail": "账号名称不能为空"})
			return
		}
		meta, ok := s.editAccount(w, id, func(m *accounts.Meta) { m.Name = trimmedName })
		if !ok {
			return
		}
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
	case action == "activate" && r.Method == http.MethodPost:
		s.writeAccountActivation(w, r, id, nil)
	case action == "detect-email" && r.Method == http.MethodPost:
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		before, cookies, ok := s.readProbeCredentials(w, id)
		if !ok {
			return
		}
		proxy := s.effectiveAccountProxy(before)
		email, err := accounts.ProbeAccountEmail(ctx, cookies, before.AuthUser, proxy)
		if err != nil {
			logging.Debug("accounts", "探测账号 %s 邮箱失败: %s", id, logging.RedactText(err.Error()))
		}
		checkedAt := float64(time.Now().UnixMilli()) / 1000
		tier, tierErr := accounts.ProbeAccountTier(ctx, cookies, before.AuthUser, proxy)
		if tierErr != nil {
			logging.Debug("accounts", "探测账号 %s 订阅等级失败: %s", id, logging.RedactText(tierErr.Error()))
			tier = ""
		}
		if email != "" || tier != "" {
			var tierCheckedPtr *float64
			if tier != "" {
				tierCheckedPtr = &checkedAt
			}
			savedMeta, saved := s.commitAccountProbe(w, before, cookies, email, tier, tierCheckedPtr)
			if !saved {
				return
			}
			meta = savedMeta
			if tier != "" && id == s.Store.ActiveID() {
				s.syncActiveSession()
			}
		} else if refreshed, exists := s.Store.Get(id); exists {
			meta = refreshed
		}
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
	case action == "detect-tier" && r.Method == http.MethodPost:
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		before, cookies, ok := s.readProbeCredentials(w, id)
		if !ok {
			return
		}
		proxy := s.effectiveAccountProxy(before)
		checkedAt := float64(time.Now().UnixMilli()) / 1000
		tier, err := accounts.ProbeAccountTier(ctx, cookies, before.AuthUser, proxy)
		if err != nil {
			s.writeJSON(w, 502, map[string]any{"detail": "探测订阅等级失败: " + logging.RedactText(err.Error())})
			return
		}
		meta, saved := s.commitAccountProbe(w, before, cookies, "", tier, &checkedAt)
		if !saved {
			return
		}
		if id == s.Store.ActiveID() {
			s.syncActiveSession()
		}
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
	case action == "tier" && r.Method == http.MethodPut:
		var body struct {
			Tier string `json:"tier"`
		}
		if err := decodeBody(r, &body); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
			return
		}
		canonical, okTier := canonicalTier(body.Tier)
		if !okTier {
			s.writeJSON(w, 400, map[string]any{"detail": "无效的订阅等级，允许值: Free / Plus / Pro_Trial / Pro / Ultra / Ultra_20X"})
			return
		}
		meta, ok := s.editAccount(w, id, func(m *accounts.Meta) { m.Tier = canonical })
		if !ok {
			return
		}
		if id == s.Store.ActiveID() {
			s.syncActiveSession()
		}
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
	case action == "toggle" && r.Method == http.MethodPost:
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decodeBody(r, &body); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
			return
		}
		meta, ok := s.editAccount(w, id, func(m *accounts.Meta) {
			enabled := !m.Enabled
			if body.Enabled != nil {
				enabled = *body.Enabled
			}
			setAccountEnabled(m, enabled)
		})
		if !ok {
			return
		}
		s.finishAccountToggle(meta)
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
	case action == "group" && r.Method == http.MethodPut:
		var body struct {
			Group         *string `json:"group"`
			ExpectedGroup *string `json:"expected_group"`
		}
		if err := decodeBody(r, &body); err != nil || body.Group == nil {
			s.writeJSON(w, 400, map[string]any{"detail": "group is required"})
			return
		}
		meta, err := s.Store.SetGroup(id, *body.Group, body.ExpectedGroup, "")
		if !s.accountEditOK(w, err) {
			return
		}
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
	case action == "notes" && r.Method == http.MethodPut:
		var body struct {
			Notes *string `json:"notes"`
		}
		if err := decodeBody(r, &body); err != nil || body.Notes == nil {
			s.writeJSON(w, 400, map[string]any{"detail": "notes is required"})
			return
		}
		meta, ok := s.editAccount(w, id, func(m *accounts.Meta) { m.Notes = *body.Notes })
		if !ok {
			return
		}
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
	case action == "proxy" && r.Method == http.MethodPut:
		var body struct {
			ProxyURL *string `json:"proxy_url"`
		}
		if err := decodeBody(r, &body); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
			return
		}
		nextProxy, err := normalizedAccountProxy(body.ProxyURL)
		if err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
		meta, ok := s.editAccount(w, id, func(m *accounts.Meta) { m.ProxyURL = nextProxy })
		if !ok {
			return
		}
		if id == s.Store.ActiveID() {
			s.syncActiveSession()
		}
		s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
	case action == "rotate-cookies" && r.Method == http.MethodPost:
		if s.Keepalive != nil {
			res := s.Keepalive.RefreshAccount(r.Context(), id, "manual", true)
			status := "ok"
			if !res.OK {
				status = res.Error
				if status == "" {
					status = res.Note
				}
			}
			s.writeJSON(w, 200, map[string]any{
				"ok":         res.OK,
				"account_id": id,
				"status":     status,
				"updated":    res.Updated,
				"changed":    res.Changed,
				"note":       res.Note,
				"error":      res.Error,
			})
			return
		}
		cookies, err := s.Store.LoadCookies(id)
		if err != nil {
			s.writeJSON(w, 404, map[string]any{"detail": "账号不存在"})
			return
		}
		proxy := s.effectiveAccountProxy(meta)
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		updated, err := accounts.RotateCookies(ctx, cookies, proxy)
		if err != nil {
			s.writeJSON(w, 200, map[string]any{"ok": false, "account_id": id, "status": logging.RedactText(err.Error()), "updated": []string{}})
			return
		}
		var changed []string
		if s.Client != nil && s.Client.Session != nil {
			changed, err = s.Client.Session.CommitCookieRotation(s.Store, id, cookies, updated)
		} else {
			changed, err = s.Store.CommitCookieRotation(id, cookies, updated)
		}
		if err != nil {
			s.writeJSON(w, 200, map[string]any{"ok": false, "account_id": id, "status": logging.RedactText(err.Error()), "updated": []string{}})
			return
		}
		s.writeJSON(w, 200, map[string]any{"ok": true, "account_id": id, "status": "ok", "updated": changed})
	default:
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
	}
}

var errAccountProfileChanged = errors.New("账号资料已变化，请核对后再保存")

// Avoid sending two large strings in the same 1 MiB management request.
// These fields are already displayed verbatim. Unlike the masked proxy, the
// content tag may stay stable across process restarts.
func largeTextRevision(text string) string {
	if len(text) <= 4096 {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
}

func (s *Server) patchAccountProfile(w http.ResponseWriter, r *http.Request, id, action string) {
	var body struct {
		Name                  *string         `json:"name"`
		ExpectedName          *string         `json:"expected_name"`
		NameRevision          *string         `json:"expected_name_revision"`
		Notes                 *string         `json:"notes"`
		ExpectedNotes         *string         `json:"expected_notes"`
		NotesRevision         *string         `json:"expected_notes_revision"`
		ProxyURL              json.RawMessage `json:"proxy_url"`
		ExpectedProxyRevision *string         `json:"expected_proxy_revision"`
	}
	if err := decodeBody(r, &body); err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeJSON(w, 413, map[string]any{"detail": "账号资料请求超过 1 MiB，请缩短内容后再保存"})
		} else {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		}
		return
	}
	var edit func(*accounts.Meta) (bool, error)
	switch action {
	case "", "notes":
		next, expected, revision := body.Notes, body.ExpectedNotes, body.NotesRevision
		if action == "" {
			next, expected, revision = body.Name, body.ExpectedName, body.NameRevision
		}
		if next == nil || (expected == nil) == (revision == nil) || (revision != nil && *revision == "") {
			s.writeJSON(w, 400, map[string]any{"detail": "请提供新值及该字段的原值或版本"})
			return
		}
		if action == "" {
			*next = strings.TrimSpace(*next)
			if *next == "" {
				s.writeJSON(w, 400, map[string]any{"detail": "账号名称不能为空"})
				return
			}
		}
		edit = func(m *accounts.Meta) (bool, error) {
			field := &m.Notes
			if action == "" {
				field = &m.Name
			}
			if expected != nil && *field != *expected || revision != nil && largeTextRevision(*field) != *revision {
				return false, errAccountProfileChanged
			}
			if *field == *next {
				return false, nil
			}
			*field = *next
			return true, nil
		}
	case "proxy":
		var raw *string
		if body.ExpectedProxyRevision == nil || json.Unmarshal(body.ProxyURL, &raw) != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "proxy_url and expected_proxy_revision are required"})
			return
		}
		proxy, err := normalizedAccountProxy(raw)
		if err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
		edit = func(m *accounts.Meta) (bool, error) {
			if accountProxyRevision(*m) != *body.ExpectedProxyRevision {
				return false, errAccountProfileChanged
			}
			if m.ProxyURL == nil && proxy == nil || m.ProxyURL != nil && proxy != nil && *m.ProxyURL == *proxy {
				return false, nil
			}
			m.ProxyURL = proxy
			return true, nil
		}
	default:
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
		return
	}
	meta, changed, err := s.Store.EditIfChanged(id, edit)
	if !s.accountEditOK(w, err) {
		return
	}
	if changed && action == "proxy" && id == s.Store.ActiveID() {
		s.syncActiveSession()
	}
	s.writeJSON(w, 200, accountResponse(meta, s.isAdminPasswordSession(r)))
}

func normalizedAccountProxy(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	proxy := strings.TrimSpace(*raw)
	if proxy == "" {
		return nil, nil
	}
	if !validProxy(proxy) {
		return nil, errors.New("代理地址无效：需为 http(s):// / socks5:// / turn: / sstp:// 完整地址或 host:port 形式")
	}
	return &proxy, nil
}

func (s *Server) readProbeCredentials(w http.ResponseWriter, id string) (accounts.Meta, map[string]string, bool) {
	meta, cookies, err := s.Store.LoadCredentials(id)
	switch {
	case errors.Is(err, accounts.ErrAccountNotFound):
		s.writeJSON(w, 404, map[string]any{"detail": "账号不存在"})
	case err != nil || len(cookies) == 0:
		s.writeJSON(w, 400, map[string]any{"detail": "账号缺少有效 Cookie"})
	default:
		return meta, cookies, true
	}
	return accounts.Meta{}, nil, false
}

func (s *Server) commitAccountProbe(w http.ResponseWriter, before accounts.Meta, cookies map[string]string, email, tier string, checkedAt *float64) (accounts.Meta, bool) {
	meta, err := s.Store.CommitAccountProbe(before, cookies, email, tier, checkedAt)
	switch {
	case errors.Is(err, accounts.ErrAccountNotFound):
		s.writeJSON(w, 404, map[string]any{"detail": err.Error()})
	case errors.Is(err, accounts.ErrCookiesChanged), errors.Is(err, accounts.ErrAccountProbeStale):
		s.writeJSON(w, 409, map[string]any{"detail": err.Error()})
	case err != nil:
		s.writeJSON(w, 500, map[string]any{"detail": "保存账号探测结果失败"})
	}
	return meta, err == nil
}

func (s *Server) editAccount(w http.ResponseWriter, id string, edit func(*accounts.Meta)) (accounts.Meta, bool) {
	meta, err := s.Store.Edit(id, edit)
	return meta, s.accountEditOK(w, err)
}

func (s *Server) accountEditOK(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, errAccountProfileChanged):
		s.writeJSON(w, 409, map[string]any{"detail": err.Error(), "code": "account_edit_conflict"})
	case errors.Is(err, accounts.ErrGroupChanged):
		s.writeJSON(w, 409, map[string]any{"detail": err.Error()})
	case errors.Is(err, accounts.ErrAccountNotFound):
		s.writeJSON(w, 404, map[string]any{"detail": err.Error()})
	case err != nil:
		s.writeJSON(w, 500, map[string]any{"detail": err.Error()})
	}
	return err == nil
}

func validPortString(port string) bool {
	if port == "" {
		return true
	}
	p, err := strconv.Atoi(port)
	return err == nil && p > 0 && p <= 65535
}

func validProxy(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{"http://", "https://", "socks5://", "socks5h://", "sstp://"} {
		if strings.HasPrefix(lower, prefix) {
			u, err := url.Parse(s)
			return err == nil && u.Hostname() != "" && validPortString(u.Port())
		}
	}
	for _, prefix := range []string{"turn:", "turns:", "sstp:"} {
		if strings.HasPrefix(lower, prefix) {
			rest := strings.TrimPrefix(s[len(prefix):], "//")
			u, err := url.Parse("http://" + rest)
			return err == nil && u.Hostname() != "" && validPortString(u.Port())
		}
	}
	// Bare host:port
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" || port == "" {
		return false
	}
	return validPortString(port)
}

func canonicalTier(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "free":
		return "Free", true
	case "plus":
		return "Plus", true
	case "pro_trial", "pro-trial", "protrial", "trial_pro", "trial-pro", "trialpro":
		return "Pro_Trial", true
	case "pro":
		return "Pro", true
	case "ultra":
		return "Ultra", true
	case "ultra_20x", "ultra20x", "ultra-20x":
		return "Ultra_20X", true
	default:
		return "", false
	}
}

func (s *Server) handleGroupMembers(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.SplitN(rest, "/", 2)
	cookieID, decodeErr := url.PathUnescape(parts[0])
	if decodeErr != nil || cookieID == "" {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid cookie group"})
		return
	}
	isMembersPath := len(parts) == 2 && parts[1] == "members"
	isLegacyGroupDelete := len(parts) == 1 && r.Method == http.MethodDelete && cookieID != ""
	if !isMembersPath && !isLegacyGroupDelete {
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
		return
	}
	if r.Method == http.MethodGet {
		members, rev := s.Store.CookieGroup(cookieID)
		if len(members) == 0 {
			s.writeJSON(w, 404, map[string]any{"detail": "未找到该凭据组"})
			return
		}
		s.writeJSON(w, 200, map[string]any{"revision": rev, "members": members, "profiles_checked": true})
		return
	}
	if r.Method == http.MethodDelete {
		expected := strings.TrimSpace(r.URL.Query().Get("expected_revision"))
		if isLegacyGroupDelete && expected == "" {
			_, rev := s.Store.CookieGroup(cookieID)
			expected = rev
		} else if expected == "" {
			s.writeJSON(w, 400, map[string]any{"detail": "expected_revision is required"})
			return
		}
		deleted, err := s.Store.DeleteCookieGroup(cookieID, expected)
		if errors.Is(err, accounts.ErrCookieGroupChanged) {
			s.writeJSON(w, 409, map[string]any{"detail": err.Error()})
			return
		}
		if err != nil {
			s.writeJSON(w, 500, map[string]any{"detail": "删除分组账号失败"})
			return
		}
		if deleted > 0 {
			if s.Rotator != nil {
				_, _ = s.Rotator.CleanupGhosts()
			}
			s.syncActiveSession()
		}
		s.writeJSON(w, 200, map[string]any{"deleted": deleted, "revision": expected})
		return
	}
	s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
}

func (s *Server) importBundleLimit() int {
	if limit := s.Settings.ImportBundleMaxBytes; limit > 0 {
		return limit
	}
	return 8 << 20
}

func (s *Server) handleImportCookies(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cookies   string `json:"cookies"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AccountID string `json:"account_id"`
		AuthUser  string `json:"auth_user"`
		Tier      string `json:"tier"`
		ProxyURL  string `json:"proxy_url"`
	}
	if err := decodeBodyLimit(r, &body, s.importBundleLimit()); err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeJSON(w, 413, map[string]any{"detail": "请求体超过大小限制"})
			return
		}
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	proxy := strings.TrimSpace(body.ProxyURL)
	if proxy == "" {
		proxy = accounts.ExtractProxyFromText(body.Cookies)
	}
	if proxy != "" && !validProxy(proxy) {
		s.writeJSON(w, 400, map[string]any{"detail": "代理地址无效"})
		return
	}
	cookies, err := accounts.ParseRawCookies(body.Cookies)
	if err != nil || len(cookies) == 0 {
		s.writeJSON(w, 400, map[string]any{"detail": "未解析到有效 cookie"})
		return
	}
	id := body.AccountID
	if id == "" {
		id = "acct_" + randomHex(6)
	}
	if !accounts.IsValidAccountID(id) {
		s.writeJSON(w, 400, map[string]any{"detail": "invalid account id"})
		return
	}
	if body.AuthUser == "" {
		body.AuthUser = "0"
	}
	tier := "Free"
	if canonical, ok := canonicalTier(body.Tier); ok {
		tier = canonical
	} else if strings.TrimSpace(body.Tier) != "" {
		tier = strings.TrimSpace(body.Tier)
	}
	cid := "ck_" + randomHex(8)
	meta := accounts.Meta{
		ID: id, Name: body.Name, CreatedAt: time.Now().UTC().Format("2006-01-02 15:04:05"),
		AuthUser: body.AuthUser, CookieID: &cid, Tier: tier, Enabled: true, Group: "default",
	}
	if body.Email != "" {
		meta.Email = &body.Email
	}
	if proxy != "" {
		meta.ProxyURL = &proxy
	}
	if err := s.Store.Create(meta, cookies); err != nil {
		s.writeJSON(w, 400, map[string]any{"detail": err.Error()})
		return
	}
	s.syncActiveSession()
	var proxyOut any
	if proxy != "" {
		if s.isAdminPasswordSession(r) {
			proxyOut = proxy
		} else {
			proxyOut = logging.RedactText(proxy)
		}
	}
	s.writeJSON(w, 200, map[string]any{
		"account_id": id, "name": meta.Name, "cookie_count": len(cookies),
		"auth_user": meta.AuthUser, "tier": meta.Tier, "proxy_url": proxyOut,
	})
}

func (s *Server) handleProbeImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cookies    string `json:"cookies"`
		NamePrefix string `json:"name_prefix"`
		ProxyURL   string `json:"proxy_url"`
	}
	if err := decodeBodyLimit(r, &body, s.importBundleLimit()); err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeJSON(w, 413, map[string]any{"detail": "请求体超过大小限制"})
			return
		}
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	proxy := strings.TrimSpace(body.ProxyURL)
	if proxy == "" {
		proxy = accounts.ExtractProxyFromText(body.Cookies)
	}
	if proxy != "" && !validProxy(proxy) {
		s.writeJSON(w, 400, map[string]any{"detail": "代理地址无效"})
		return
	}
	cookies, err := accounts.ParseRawCookies(body.Cookies)
	if err != nil || len(cookies) == 0 {
		s.writeJSON(w, 400, map[string]any{"detail": "未探测到有效已登录 Google 账号"})
		return
	}
	probeProxy := proxy
	if probeProxy == "" {
		probeProxy = s.globalProxyURL()
	}
	probeCtx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	probed, probeErr := accounts.ProbeGoogleAccountsDetailed(probeCtx, cookies, probeProxy)
	if r.Context().Err() != nil {
		logging.Warning("accounts", "probe-import aborted by client before save (probed=%d): %v", len(probed), r.Context().Err())
		s.writeJSON(w, 499, map[string]any{"detail": "探测请求已取消，未保存不完整结果"})
		return
	}
	if errors.Is(probeErr, context.DeadlineExceeded) || errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
		s.writeJSON(w, 504, map[string]any{"detail": "子账号探测超时，未保存不完整结果；请检查代理连通性或重试"})
		return
	}
	if probeErr != nil {
		detail := logging.RedactText(probeErr.Error())
		if len(probed) > 0 {
			s.writeJSON(w, 502, map[string]any{"detail": fmt.Sprintf("子账号探测中途中断（已探测 %d 个），未保存不完整结果：%s", len(probed), detail)})
			return
		}
		s.writeJSON(w, 502, map[string]any{"detail": "子账号探测失败：" + detail})
		return
	}
	if len(probed) == 0 {
		s.writeJSON(w, 400, map[string]any{"detail": "未探测到有效已登录 Google 账号"})
		return
	}
	cookieGroup := "ck_" + randomHex(8)
	prefix := strings.TrimSpace(body.NamePrefix)
	imported := make([]accountView, 0, len(probed))
	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05")
	nowEpoch := float64(time.Now().Unix())
	for _, sub := range probed {
		id := "acct_" + randomHex(6)
		name := sub.Name
		if name == "" {
			if sub.Email != "" {
				name = sub.Email
			} else {
				name = "Account u/" + sub.AuthUser
			}
		}
		if prefix != "" {
			name = prefix + " " + name
		}
		tier := sub.Tier
		if tier == "" {
			tier = "Free"
		}
		cid := cookieGroup
		meta := accounts.Meta{
			ID:            id,
			Name:          name,
			CreatedAt:     nowStr,
			AuthUser:      sub.AuthUser,
			CookieID:      &cid,
			Tier:          tier,
			TierCheckedAt: &nowEpoch,
			Enabled:       true,
			Group:         "default",
		}
		if sub.Email != "" {
			email := sub.Email
			meta.Email = &email
		}
		if proxy != "" {
			p := proxy
			meta.ProxyURL = &p
		}
		if err := s.Store.Create(meta, cookies); err != nil {
			logging.Warning("accounts", "probe-import create failed for u/%s: %v", sub.AuthUser, err)
			continue
		}
		imported = append(imported, accountResponse(meta, s.isAdminPasswordSession(r)))
	}
	if len(imported) == 0 {
		s.writeJSON(w, 500, map[string]any{"detail": "探测到账号但保存失败"})
		return
	}
	s.syncActiveSession()
	s.writeJSON(w, 200, map[string]any{"imported_count": len(imported), "accounts": imported})
}

func (s *Server) allowedImportRoots() []string {
	var roots []string
	if envRoots := strings.TrimSpace(os.Getenv("AISTUDIO_IMPORT_ROOTS")); envRoots != "" {
		for _, part := range strings.FieldsFunc(envRoots, func(r rune) bool {
			return r == os.PathListSeparator || r == ','
		}) {
			if p := strings.TrimSpace(part); p != "" {
				if abs, err := filepath.Abs(p); err == nil {
					roots = append(roots, abs)
				}
			}
		}
	}
	if s.Settings != nil && strings.TrimSpace(s.Settings.DataDir) != "" {
		if abs, err := filepath.Abs(s.Settings.DataDir); err == nil {
			roots = append(roots, abs)
		}
	}
	return roots
}

func (s *Server) resolveAllowedImportPath(rawPath string) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", fmt.Errorf("empty path")
	}
	abs, err := filepath.Abs(filepath.Clean(rawPath))
	if err != nil {
		return "", err
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(filepath.Ext(realPath), ".json") {
		return "", fmt.Errorf("only .json bundle files are allowed")
	}
	for _, root := range s.allowedImportRoots() {
		realRoot := root
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			realRoot = resolved
		}
		rel, err := filepath.Rel(realRoot, realPath)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return realPath, nil
		}
	}
	return "", fmt.Errorf("path outside allowed import roots")
}

func parseBundleCookies(raw json.RawMessage) (map[string]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, fmt.Errorf("empty cookies")
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return accounts.ParseRawCookies(asStr)
	}
	return accounts.ParseRawCookies(trimmed)
}

type bundleAccountItem struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Email       string          `json:"email"`
	Cookies     json.RawMessage `json:"cookies"`
	AuthUser    string          `json:"auth_user"`
	AuthUserAlt string          `json:"authUser"`
	Tier        string          `json:"tier"`
	G1TierAlt   string          `json:"g1Tier"`
	ProxyURL    string          `json:"proxy_url"`
	Group       string          `json:"group"`
	Notes       string          `json:"notes"`
	Enabled     *bool           `json:"enabled"`
	CookieID    *string         `json:"cookie_id"`
}

func isBrowserCookieExportArray(raw []byte) bool {
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) == 0 {
		return false
	}
	for _, row := range rows {
		if row == nil {
			return false
		}
		if _, hasCookies := row["cookies"]; hasCookies {
			return false
		}
		name, okName := row["name"].(string)
		val, hasVal := row["value"]
		if !okName || !hasVal || name == "" {
			return false
		}
		switch val.(type) {
		case map[string]any, []any:
			return false
		}
	}
	return true
}

func extractBundleAccounts(data []byte) ([]bundleAccountItem, bool, error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	if trimmed == "" {
		return nil, false, fmt.Errorf("empty bundle")
	}
	// Shape 1: top-level array of account objects OR single browser cookie export array.
	if strings.HasPrefix(trimmed, "[") {
		if isBrowserCookieExportArray([]byte(trimmed)) {
			return []bundleAccountItem{{
				Name:    "Browser Cookie Import",
				Cookies: json.RawMessage(trimmed),
			}}, true, nil
		}
		var list []bundleAccountItem
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, false, err
		}
		return list, false, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return nil, false, err
	}
	// Shape 2 & 3: {"accounts": ...} or {"profiles": ...}.
	rawAccs, hasAccs := obj["accounts"]
	if !hasAccs {
		rawAccs, hasAccs = obj["profiles"]
	}
	if hasAccs {
		accTrim := strings.TrimSpace(string(rawAccs))
		if strings.HasPrefix(accTrim, "[") {
			var list []bundleAccountItem
			if err := json.Unmarshal(rawAccs, &list); err != nil {
				return nil, false, err
			}
			return list, false, nil
		}
		if strings.HasPrefix(accTrim, "{") {
			var m map[string]bundleAccountItem
			if err := json.Unmarshal(rawAccs, &m); err != nil {
				return nil, false, err
			}
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			out := make([]bundleAccountItem, 0, len(keys))
			for _, k := range keys {
				item := m[k]
				if strings.TrimSpace(item.ID) == "" && accounts.IsValidAccountID(k) {
					item.ID = k
				}
				out = append(out, item)
			}
			return out, false, nil
		}
		return nil, false, fmt.Errorf("invalid accounts field")
	}
	// Shape 4: single account object with top-level "cookies".
	if _, hasCookies := obj["cookies"]; hasCookies {
		var single bundleAccountItem
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil, false, err
		}
		return []bundleAccountItem{single}, false, nil
	}
	// Shape 5: top-level map of account objects keyed by ID/name.
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []bundleAccountItem
	for _, k := range keys {
		rawVal := strings.TrimSpace(string(obj[k]))
		if !strings.HasPrefix(rawVal, "{") {
			continue
		}
		var item bundleAccountItem
		if err := json.Unmarshal(obj[k], &item); err != nil {
			continue
		}
		if len(item.Cookies) == 0 {
			continue
		}
		if strings.TrimSpace(item.ID) == "" && accounts.IsValidAccountID(k) {
			item.ID = k
		}
		if strings.TrimSpace(item.Name) == "" {
			item.Name = k
		}
		out = append(out, item)
	}
	return out, false, nil
}

func (s *Server) handleImportBundle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FilePath string          `json:"file_path"`
		Content  string          `json:"content"`
		Accounts json.RawMessage `json:"accounts"`
	}
	if err := decodeBodyLimit(r, &body, s.importBundleLimit()); err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeJSON(w, 413, map[string]any{"detail": "导入文件过大，超过大小限制"})
			return
		}
		s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
		return
	}
	var items []bundleAccountItem
	var singleCookieExport bool
	if rawAccs := strings.TrimSpace(string(body.Accounts)); rawAccs != "" && rawAccs != "null" {
		wrapped, _ := json.Marshal(map[string]json.RawMessage{"accounts": body.Accounts})
		parsed, cookieOnly, err := extractBundleAccounts(wrapped)
		if err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "账号条目的 Cookie JSON 格式无效"})
			return
		}
		items = parsed
		singleCookieExport = cookieOnly
	}
	if len(items) == 0 && strings.TrimSpace(body.Content) != "" {
		parsed, cookieOnly, err := extractBundleAccounts([]byte(body.Content))
		if err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "账号条目的 Cookie JSON 格式无效"})
			return
		}
		items = parsed
		singleCookieExport = cookieOnly
	}
	if len(items) == 0 && strings.TrimSpace(body.FilePath) != "" {
		safePath, err := s.resolveAllowedImportPath(body.FilePath)
		if err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "文件路径不在允许的导入目录内（仅允许 data 目录或 AISTUDIO_IMPORT_ROOTS 下的 .json 文件）"})
			return
		}
		data, err := readFileLimited(safePath, s.importBundleLimit())
		if err != nil {
			if errors.Is(err, ErrBodyTooLarge) {
				s.writeJSON(w, 413, map[string]any{"detail": "导入文件过大，超过大小限制"})
				return
			}
			s.writeJSON(w, 400, map[string]any{"detail": "读取或解析导入文件失败"})
			return
		}
		parsed, cookieOnly, err := extractBundleAccounts(data)
		if err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "文件不存在或不是有效 JSON 文件"})
			return
		}
		items = parsed
		singleCookieExport = cookieOnly
	}
	if len(items) == 0 {
		s.writeJSON(w, 400, map[string]any{"detail": "未解析到任何包含有效 cookies 的账号条目"})
		return
	}
	revealProxy := s.isAdminPasswordSession(r)
	imported := make([]accountView, 0, len(items))
	var toAutoProbe []struct {
		meta    accounts.Meta
		cookies map[string]string
		proxy   string
	}
	for idx, item := range items {
		cookies, err := parseBundleCookies(item.Cookies)
		if err != nil || len(cookies) == 0 {
			continue
		}
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = "acct_" + randomHex(6)
		}
		if !accounts.IsValidAccountID(id) {
			continue
		}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = fmt.Sprintf("Account %d", idx+1)
		}
		authUser := strings.TrimSpace(item.AuthUser)
		if authUser == "" {
			authUser = strings.TrimSpace(item.AuthUserAlt)
		}
		if authUser == "" {
			authUser = "0"
		}
		group := strings.TrimSpace(item.Group)
		if group == "" {
			group = "default"
		}
		enabled := true
		if item.Enabled != nil {
			enabled = *item.Enabled
		}
		rawTier := strings.TrimSpace(item.Tier)
		if rawTier == "" {
			rawTier = strings.TrimSpace(item.G1TierAlt)
		}
		tier := "Free"
		if canonical, ok := canonicalTier(rawTier); ok {
			tier = canonical
		} else if rawTier != "" {
			tier = rawTier
		}
		cid := "ck_" + randomHex(8)
		if item.CookieID != nil && strings.TrimSpace(*item.CookieID) != "" {
			cid = strings.TrimSpace(*item.CookieID)
		}
		meta := accounts.Meta{
			ID:        id,
			Source:    "bundle",
			Name:      name,
			CreatedAt: time.Now().UTC().Format("2006-01-02 15:04:05"),
			AuthUser:  authUser,
			CookieID:  &cid,
			Tier:      tier,
			Enabled:   enabled,
			Group:     group,
			Notes:     item.Notes,
		}
		if item.Email != "" {
			email := strings.TrimSpace(item.Email)
			if email != "" {
				meta.Email = &email
			}
		}
		proxy := strings.TrimSpace(item.ProxyURL)
		if proxy != "" && validProxy(proxy) {
			meta.ProxyURL = &proxy
		} else {
			proxy = ""
		}
		if err := s.Store.Create(meta, cookies); err != nil {
			logging.Warning("accounts", "import bundle failed for %s: %v", id, err)
			continue
		}
		if !singleCookieExport && (meta.Email == nil || rawTier == "") && accounts.HasCoreCookies(cookies) {
			effProxy := s.effectiveAccountProxy(meta)
			toAutoProbe = append(toAutoProbe, struct {
				meta    accounts.Meta
				cookies map[string]string
				proxy   string
			}{meta: meta, cookies: cookies, proxy: effProxy})
		}
		imported = append(imported, accountResponse(meta, revealProxy))
	}
	if len(imported) == 0 {
		s.writeJSON(w, 400, map[string]any{"detail": "未成功导入任何包含有效 cookies 的账号条目"})
		return
	}
	if len(toAutoProbe) > 0 {
		store := s.Store
		s.startProbe(func(parent context.Context) {
			for _, task := range toAutoProbe {
				if parent.Err() != nil {
					return
				}
				ctx, cancel := context.WithTimeout(parent, 6*time.Second)
				email := ""
				if task.meta.Email == nil {
					email, _ = accounts.ProbeAccountEmail(ctx, task.cookies, task.meta.AuthUser, task.proxy)
				}
				tier, _ := accounts.ProbeAccountTier(ctx, task.cookies, task.meta.AuthUser, task.proxy)
				cancel()
				if tier == "Free" {
					tier = ""
				}
				if email != "" || tier != "" {
					checkedAt := float64(time.Now().UnixMilli()) / 1000
					var checkedPtr *float64
					if tier != "" {
						checkedPtr = &checkedAt
					}
					if _, err := store.CommitAccountProbe(task.meta, task.cookies, email, tier, checkedPtr); err != nil && !errors.Is(err, accounts.ErrAccountProbeStale) && !errors.Is(err, accounts.ErrAccountNotFound) {
						logging.Warning("accounts", "saving probe for %s: %v", task.meta.ID, err)
					}
				}
			}
		})
	}
	s.syncActiveSession()
	s.writeJSON(w, 200, map[string]any{"imported_count": len(imported), "accounts": imported})
}

func readFileLimited(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if limit <= 0 {
		limit = 8 << 20
	}
	if info.Size() > int64(limit) {
		return nil, ErrBodyTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, ErrBodyTooLarge
	}
	return data, nil
}
