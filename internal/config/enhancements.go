package config

import (
	"fmt"
	"strconv"
	"strings"
)

// CacheReplaySettings configures transparent fingerprint-based disconnect replay.
type CacheReplaySettings struct {
	Enabled    bool `json:"enabled"`
	TTLSeconds int  `json:"ttl_seconds"`
	MaxEntries int  `json:"max_entries"`
}

// DefaultCacheReplaySettings returns safe defaults (disabled by default).
func DefaultCacheReplaySettings() CacheReplaySettings {
	return CacheReplaySettings{
		Enabled:    false,
		TTLSeconds: 600,
		MaxEntries: 20,
	}
}

func enhancementSection(snap Snapshot) map[string]any {
	enh, _ := snap.Document["enhancements"].(map[string]any)
	return enh
}

// HideNativeThinking reports whether global mode=1 hiding is enabled.
func HideNativeThinking() bool {
	return HideNativeThinkingFrom(Read())
}

// HideNativeThinkingFrom reads enhancements.hide_native_thinking.enabled from snap.
func HideNativeThinkingFrom(snap Snapshot) bool {
	raw, _ := enhancementSection(snap)["hide_native_thinking"].(map[string]any)
	b, _ := raw["enabled"].(bool)
	return b
}

// CacheReplayConfig reads enhancements.cache_replay from the active config snapshot.
func CacheReplayConfig() CacheReplaySettings {
	return CacheReplayConfigFrom(Read())
}

// CacheReplayConfigFrom reads and clamps enhancements.cache_replay from snap.
func CacheReplayConfigFrom(snap Snapshot) CacheReplaySettings {
	out := DefaultCacheReplaySettings()
	raw, _ := enhancementSection(snap)["cache_replay"].(map[string]any)
	if b, ok := raw["enabled"].(bool); ok {
		out.Enabled = b
	}
	if ttl, ok := parseConfigInt(raw["ttl_seconds"]); ok {
		out.TTLSeconds = ttl
	}
	if maxN, ok := parseConfigInt(raw["max_entries"]); ok {
		out.MaxEntries = maxN
	}
	out.TTLSeconds = max(30, min(3600, out.TTLSeconds))
	out.MaxEntries = max(1, min(100, out.MaxEntries))
	return out
}

// ValidateCacheReplayInput validates user-submitted cache replay fields before persistence.
func ValidateCacheReplayInput(ttlSeconds, maxEntries *int) error {
	if ttlSeconds != nil && (*ttlSeconds < 30 || *ttlSeconds > 3600) {
		return fmt.Errorf("cache_replay.ttl_seconds 必须是 30~3600 的整数")
	}
	if maxEntries != nil && (*maxEntries < 1 || *maxEntries > 100) {
		return fmt.Errorf("cache_replay.max_entries 必须是 1~100 的整数")
	}
	return nil
}

func parseConfigInt(v any) (int, bool) {
	if raw, ok := v.(string); ok {
		i, err := strconv.Atoi(strings.TrimSpace(raw))
		return i, err == nil
	}
	return quotaInteger(v)
}
