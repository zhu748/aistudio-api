package application

import (
	"encoding/json"
	"fmt"
	"io"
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
	models   map[string]*ModelStatsItem // Load and Record initialize each row and its FinishReasons.
	tz       *time.Location
	stateGen uint64 // Protected by mu with models.
	savedGen uint64 // Only Save accesses this, under saveMu.

	// Records in one second share an immutable timestamp. Snapshot copies it.
	lastSecond int64
	lastStamp  *string
}

const maxTrackedModels = 1000

// NewStats creates a stats collector.
func NewStats(path string, persist bool, timezone string) *Stats {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	return &Stats{path: path, persist: persist, models: map[string]*ModelStatsItem{}, tz: loc}
}

// A special file can block startup on open or be replaced by Save's rename.
func (s *Stats) checkSnapshotFile() error {
	info, err := os.Stat(s.path)
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("stats snapshot %q is not a regular file", s.path)
	}
	return err
}

// Load reads persisted stats.
func (s *Stats) Load() {
	if !s.persist || s.checkSnapshotFile() != nil {
		return
	}
	f, err := os.Open(s.path)
	if err != nil {
		return
	}
	defer f.Close()
	// Decode rows individually, in file order as in the Python loader. A
	// single malformed value must not erase the other models' counters.
	d := json.NewDecoder(f)
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return
	}
	sanitized := make(map[string]*ModelStatsItem)
	var row *ModelStatsItem
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return
		}
		var dest any = &row
		if len(sanitized) == maxTrackedModels && sanitized[key] == nil {
			// Consume and check the rest of the document without retaining more models.
			dest = &struct{}{}
		}
		if err := d.Decode(dest); err != nil {
			// A type mismatch consumes the row. Syntax and read errors invalidate the snapshot.
			if _, mismatch := err.(*json.UnmarshalTypeError); !mismatch {
				return
			}
		} else if row != nil {
			if row.FinishReasons == nil {
				row.FinishReasons = map[string]int{}
			}
			sanitized[key] = row
		}
		row = nil // Decode the next row from scratch, even after a type mismatch.
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return
	}
	if _, err := d.Token(); err != io.EOF {
		return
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
	return s.snapshotLocked(true)
}

func (s *Stats) snapshotLocked(detachTimestamps bool) map[string]ModelStatsItem {
	out := make(map[string]ModelStatsItem, len(s.models))
	for k, v := range s.models {
		item := *v
		item.FinishReasons = maps.Clone(v.FinishReasons)
		if detachTimestamps && v.LastUsed != nil {
			item.LastUsed = new(*v.LastUsed)
		}
		out[k] = item
	}
	return out
}

// Save persists dirty stats atomically.
func (s *Stats) Save() error {
	if !s.persist {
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
	snapshot := s.snapshotLocked(false) // The writer only reads our immutable timestamps.
	s.mu.Unlock()
	if err := s.checkSnapshotFile(); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := accounts.AtomicWriteJSON(s.path, snapshot, true); err != nil {
		return err
	}
	s.savedGen = gen
	return nil
}

// Record updates counters for a request.
func (s *Stats) Record(model, result string, usage map[string]any, finishReason string) {
	key := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	if key == "" {
		key = "unknown"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.models[key]
	if item == nil {
		if len(s.models) >= maxTrackedModels {
			return
		}
		item = &ModelStatsItem{FinishReasons: map[string]int{}}
		s.models[key] = item
	}
	item.Requests++
	switch result {
	case "success":
		item.Success++
	case "rate_limited":
		item.RateLimited++
	case "error", "errors":
		item.Errors++
	}
	if usage != nil {
		prompt, _ := asInt(usage["prompt_tokens"])
		completion, _ := asInt(usage["completion_tokens"])
		total, _ := asInt(usage["total_tokens"])
		if total == 0 {
			total = prompt + completion
		}
		item.PromptTokens += prompt
		item.CompletionTokens += completion
		item.TotalTokens += total
		cached, _ := asInt(usage["cached_tokens"])
		details, _ := usage["completion_tokens_details"].(map[string]any)
		if details == nil {
			details = usage
		}
		reasoning, _ := asInt(details["reasoning_tokens"])
		item.CachedTokens += cached
		item.ReasoningTokens += reasoning
	}
	if finishReason = strings.ToUpper(strings.TrimSpace(finishReason)); finishReason != "" {
		item.FinishReasons[finishReason]++
	}
	now := time.Now()
	if sec := now.Unix(); s.lastStamp == nil || sec != s.lastSecond {
		s.lastStamp, s.lastSecond = new(now.In(s.tz).Format(time.DateTime)), sec
	}
	item.LastUsed = s.lastStamp
	s.stateGen++
}
