package application

import (
	"encoding/json"
	"maps"
	"os"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"aistudioapi/internal/accounts"
)

// ModelStatsItem is a per-model statistics record.
type ModelStatsItem struct {
	Requests         int            `json:"requests"`
	Success          int            `json:"success"`
	RateLimited      int            `json:"rate_limited"`
	Errors           int            `json:"errors"`
	PromptTokens     int            `json:"prompt_tokens"`
	CompletionTokens int            `json:"completion_tokens"`
	ReasoningTokens  int            `json:"reasoning_tokens"`
	CachedTokens     int            `json:"cached_tokens"`
	TotalTokens      int            `json:"total_tokens"`
	FinishReasons    map[string]int `json:"finish_reasons"`
	LastUsed         *string        `json:"last_used"`
}

// Stats tracks per-model usage and persists snapshots.
type Stats struct {
	mu       sync.Mutex
	saveMu   sync.Mutex
	path     string
	persist  bool
	models   map[string]*ModelStatsItem
	tz       *time.Location
	timezone string
	stateGen uint64
	savedGen uint64
}

// NewStats creates a stats collector.
func NewStats(path string, persist bool, timezone string) *Stats {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	return &Stats{path: path, persist: persist, models: map[string]*ModelStatsItem{}, tz: loc, timezone: timezone}
}

// Load reads persisted stats.
func (s *Stats) Load() {
	if s == nil {
		return
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var doc map[string]*ModelStatsItem
	if err := json.Unmarshal(b, &doc); err != nil || doc == nil {
		return
	}
	sanitized := make(map[string]*ModelStatsItem, len(doc))
	for k, v := range doc {
		if v == nil {
			continue
		}
		if v.FinishReasons == nil {
			v.FinishReasons = map[string]int{}
		}
		sanitized[k] = v
	}
	s.mu.Lock()
	s.models = sanitized
	s.mu.Unlock()
}

// Snapshot returns a copy of the stats map.
func (s *Stats) Snapshot() map[string]ModelStatsItem {
	if s == nil {
		return map[string]ModelStatsItem{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *Stats) snapshotLocked() map[string]ModelStatsItem {
	out := make(map[string]ModelStatsItem, len(s.models))
	for k, v := range s.models {
		if v == nil {
			continue
		}
		item := *v
		item.FinishReasons = maps.Clone(v.FinishReasons)
		if v.LastUsed != nil {
			lastUsed := *v.LastUsed
			item.LastUsed = &lastUsed
		}
		out[k] = item
	}
	return out
}

// Save persists dirty stats atomically.
func (s *Stats) Save() error {
	if s == nil || !s.persist {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	gen := s.stateGen
	if gen == s.savedGen {
		s.mu.Unlock()
		return nil
	}
	snapshot := s.snapshotLocked()
	s.mu.Unlock()
	if err := accounts.AtomicWriteJSON(s.path, snapshot, true); err != nil {
		return err
	}
	s.mu.Lock()
	if gen > s.savedGen {
		s.savedGen = gen
	}
	s.mu.Unlock()
	return nil
}

// Record updates counters for a request.
func (s *Stats) Record(model, result string, usage map[string]any, finishReason string) {
	if s == nil {
		return
	}
	key := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	if key == "" {
		key = "unknown"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.models[key]
	if item == nil {
		if len(s.models) >= 1000 {
			return
		}
		item = &ModelStatsItem{FinishReasons: map[string]int{}}
		s.models[key] = item
	}
	if item.FinishReasons == nil {
		item.FinishReasons = map[string]int{}
	}
	item.Requests++
	switch result {
	case "success":
		item.Success++
	case "rate_limited":
		item.RateLimited++
	default:
		item.Errors++
	}
	if usage != nil {
		if n, ok := asInt(usage["prompt_tokens"]); ok {
			item.PromptTokens += n
		}
		if n, ok := asInt(usage["completion_tokens"]); ok {
			item.CompletionTokens += n
		}
		if n, ok := asInt(usage["cached_tokens"]); ok {
			item.CachedTokens += n
		}
		if n, ok := asInt(usage["total_tokens"]); ok {
			item.TotalTokens += n
		}
		if details, ok := usage["completion_tokens_details"].(map[string]any); ok {
			if n, ok := asInt(details["reasoning_tokens"]); ok {
				item.ReasoningTokens += n
			}
		} else if n, ok := asInt(usage["reasoning_tokens"]); ok {
			item.ReasoningTokens += n
		}
	}
	if finishReason != "" {
		item.FinishReasons[finishReason]++
	}
	now := time.Now().In(s.tz).Format("2006-01-02 15:04:05")
	item.LastUsed = &now
	s.stateGen++
}

// Report returns the stats payload used by /stats (models keyed by model ID).
func (s *Stats) Report() map[string]any {
	snap := s.Snapshot()
	var totalRequests, totalSuccess, totalRateLimited, totalErrors, totalTokens int
	var totalPrompt, totalCompletion, totalReasoning, totalCached int
	models := make(map[string]any, len(snap))
	for k, v := range snap {
		totalRequests += v.Requests
		totalSuccess += v.Success
		totalRateLimited += v.RateLimited
		totalErrors += v.Errors
		totalPrompt += v.PromptTokens
		totalCompletion += v.CompletionTokens
		totalReasoning += v.ReasoningTokens
		totalCached += v.CachedTokens
		totalTokens += v.TotalTokens
		models[k] = map[string]any{
			"requests": v.Requests, "success": v.Success,
			"rate_limited": v.RateLimited, "errors": v.Errors,
			"prompt_tokens": v.PromptTokens, "completion_tokens": v.CompletionTokens,
			"reasoning_tokens": v.ReasoningTokens, "cached_tokens": v.CachedTokens,
			"total_tokens": v.TotalTokens, "finish_reasons": v.FinishReasons,
			"last_used": v.LastUsed,
		}
	}
	return map[string]any{
		"models": models,
		"totals": map[string]any{
			"requests": totalRequests, "success": totalSuccess,
			"rate_limited": totalRateLimited, "errors": totalErrors,
			"prompt_tokens": totalPrompt, "completion_tokens": totalCompletion,
			"reasoning_tokens": totalReasoning, "cached_tokens": totalCached,
			"total_tokens": totalTokens,
		},
	}
}
