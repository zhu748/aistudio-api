package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"aistudioapi/internal/accounts"
)

// Distinguish a missing value from an explicit proxy clear without copying
// a large JSON string into an intermediate RawMessage.
type profileValue struct {
	present bool
	text    *string
}

func (v *profileValue) UnmarshalJSON(data []byte) error {
	v.present = true
	return json.Unmarshal(data, &v.text)
}

// Unlike the original PATCH (which compares values), the revision also
// identifies the incarnation and detects a field changed and changed back.
func (s *Server) editAccountProfileChecked(w http.ResponseWriter, r *http.Request) {
	if !s.checkedAccountPost(w, r) {
		return
	}
	var body struct {
		ID       string       `json:"id"`
		Field    string       `json:"field"`
		Value    profileValue `json:"value"`
		Revision string       `json:"expected_revision"`
	}
	if err := decodeBodyLimit(r, &body, 1<<20); errors.Is(err, ErrBodyTooLarge) {
		s.writeJSON(w, 413, map[string]string{"detail": "账号资料请求超过 1 MiB，请缩短内容后再保存"})
		return
	} else if err != nil || !accounts.IsValidAccountID(body.ID) || !accounts.ValidProfileRevision(body.Revision) ||
		!body.Value.present || body.Field != "proxy_url" && body.Value.text == nil {
		s.writeJSON(w, 400, map[string]string{"detail": "invalid request body"})
		return
	}
	value := body.Value.text
	switch body.Field {
	case "name":
		*value = strings.TrimSpace(*value)
		if *value == "" {
			s.writeJSON(w, 400, map[string]string{"detail": "账号名称不能为空"})
			return
		}
	case "notes":
		// Keep whitespace and line endings verbatim.
	case "proxy_url":
		proxy, err := normalizedAccountProxy(value)
		if err != nil {
			s.writeJSON(w, 400, map[string]string{"detail": err.Error()})
			return
		}
		value = proxy
	default:
		s.writeJSON(w, 400, map[string]string{"detail": "invalid profile field"})
		return
	}
	meta, changed, err := s.Store.EditIfChanged(body.ID, func(m *accounts.Meta) (bool, error) {
		if m.EditRevision(body.Field) != body.Revision {
			return false, errAccountProfileChanged
		}
		if body.Field == "proxy_url" {
			if m.ProxyURL == nil && value == nil || m.ProxyURL != nil && value != nil && *m.ProxyURL == *value {
				return false, nil
			}
			m.ProxyURL = value
			return true, nil
		}
		field := &m.Notes
		if body.Field == "name" {
			field = &m.Name
		}
		if *field == *value {
			return false, nil
		}
		*field = *value
		return true, nil
	})
	if errors.Is(err, accounts.ErrAccountNotFound) || errors.Is(err, errAccountProfileChanged) {
		s.accountEditOK(w, errAccountProfileChanged)
		return
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]string{"detail": "未能保存账号资料"})
		return
	}
	// A single-field receipt must not echo other fields (including a large
	// note or an existing proxy). No credentials are needed for confirmation.
	if body.Field == "proxy_url" {
		if changed && meta.ID == s.Store.ActiveID() {
			s.syncActiveSession()
		}
		if value != nil && strings.ContainsAny(*value, "@?#") {
			value = new("***")
		}
	}
	s.writeJSON(w, 200, profileEditReceipt{
		OK: true, ID: meta.ID, Field: body.Field, Value: value, Revision: body.Revision,
		Instance: meta.EditInstance(), EditRevision: meta.EditRevision(body.Field),
	})
}

type profileEditReceipt struct {
	OK           bool    `json:"ok"`
	ID           string  `json:"id"`
	Field        string  `json:"field"`
	Value        *string `json:"value"`
	Revision     string  `json:"revision"`
	Instance     string  `json:"edit_instance"`
	EditRevision string  `json:"edit_revision"`
}
