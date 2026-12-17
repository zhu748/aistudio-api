package api

import (
	"cmp"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func compatModelID(row map[string]any) string {
	return strings.TrimPrefix(stringValue(row["name"]), "models/")
}

type openAIModel struct {
	Created int64  `json:"created"`
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

type openAIModelList struct {
	Data   []openAIModel `json:"data"`
	Object string        `json:"object"`
}

func openAIModelInfo(id string) openAIModel {
	return openAIModel{Created: 1735689600, ID: id, Object: "model", OwnedBy: "google"}
}

// Lifecycle reflects availability in the gateway's catalog, not the status of
// a model at its provider. We do not maintain a retirement or deprecation list.
const claudeCatalogLifecycle = "active"

type claudeModel struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	CreatedAt   string `json:"created_at"`
	Lifecycle   string `json:"lifecycle"`
}

type claudeModelPage struct {
	Data    []claudeModel `json:"data"`
	FirstID *string       `json:"first_id"`
	HasMore bool          `json:"has_more"`
	LastID  *string       `json:"last_id"`
}

func claudeModelInfo(id, displayName string) claudeModel {
	return claudeModel{
		Type:        "model",
		ID:          id,
		DisplayName: displayName,
		CreatedAt:   "2025-01-01T00:00:00Z",
		Lifecycle:   claudeCatalogLifecycle,
	}
}

func includesClaudeCatalog(stages []string) (includes, valid bool) {
	if len(stages) > 3 {
		return false, false
	}
	includes = len(stages) == 0
	for _, stage := range stages {
		switch stage {
		case claudeCatalogLifecycle:
			includes = true
		case "deprecated", "retired":
		default:
			return false, false
		}
	}
	return includes, true
}

func (s *Server) handleClaudeModels(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["limit"]) > 1 || len(q["before_id"]) > 1 || len(q["after_id"]) > 1 {
		s.writeCompatError(w, r, http.StatusBadRequest, "Invalid pagination query", "")
		return
	}
	limit := 20
	if q.Has("limit") {
		n, err := strconv.ParseUint(q.Get("limit"), 10, 16)
		if err != nil || n < 1 || n > 1000 {
			s.writeCompatError(w, r, http.StatusBadRequest, "limit must be an integer between 1 and 1000", "")
			return
		}
		limit = int(n)
	}
	before, after := q.Has("before_id"), q.Has("after_id")
	if before && after {
		s.writeCompatError(w, r, http.StatusBadRequest, "before_id and after_id cannot be combined", "")
		return
	}

	includeCatalog, valid := includesClaudeCatalog(q["lifecycle[]"])
	if !valid {
		s.writeCompatError(w, r, http.StatusBadRequest, "lifecycle[] must contain at most 3 values from active, deprecated, and retired", "")
		return
	}
	var catalog []map[string]any
	if includeCatalog {
		catalog = s.listModelsWithVariants()
	}
	type model struct {
		id   string
		name string
	}
	models := make([]model, 0, len(catalog))
	byID := make(map[string]int, len(catalog))
	for _, row := range catalog {
		id := compatModelID(row)
		// A model ID is itself the cursor. Keep the first occurrence so
		// identical IDs in the catalog cannot make a page repeat or skip.
		if _, exists := byID[id]; id == "" || exists {
			continue
		}
		byID[id] = len(models)
		models = append(models, model{id, stringValue(row["displayName"])})
	}

	if before || after {
		cursor := cmp.Or(q.Get("before_id"), q.Get("after_id"))
		pos, ok := byID[cursor]
		if !ok {
			s.writeCompatError(w, r, http.StatusBadRequest, "Unknown pagination cursor", "")
			return
		}
		if before {
			models = models[:pos]
		} else {
			models = models[pos+1:]
		}
	}
	page := claudeModelPage{HasMore: len(models) > limit}
	if page.HasMore {
		if before {
			models = models[len(models)-limit:]
		} else {
			models = models[:limit]
		}
	}

	page.Data = make([]claudeModel, len(models))
	for i, m := range models {
		page.Data[i] = claudeModelInfo(m.id, m.name)
	}
	if len(page.Data) > 0 {
		page.FirstID, page.LastID = &page.Data[0].ID, &page.Data[len(page.Data)-1].ID
	}
	s.writeJSON(w, http.StatusOK, page)
}
