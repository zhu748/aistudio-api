package waa

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HealthTracker is a circuit breaker over proof rejections.
type HealthTracker struct {
	mu               sync.Mutex
	rejects          []rejectEvent
	degradedUntil    time.Time
	lastTrip         *time.Time
	lastTripAccounts int
	lastTripRejects  int
	minRejects       int
	minAccounts      int
	window           time.Duration
	cooldown         time.Duration
}

type rejectEvent struct {
	at        time.Time
	accountID string
}

// NewHealthTracker creates a tracker configured from env.
func NewHealthTracker() *HealthTracker {
	t := &HealthTracker{
		minRejects:  envInt("AISTUDIO_SIGNER_CB_MIN_REJECTS", 3),
		minAccounts: envInt("AISTUDIO_SIGNER_CB_MIN_ACCOUNTS", 2),
		window:      time.Duration(envInt("AISTUDIO_SIGNER_CB_WINDOW_S", 300)) * time.Second,
		cooldown:    time.Duration(envInt("AISTUDIO_SIGNER_CB_COOLDOWN_S", 60)) * time.Second,
	}
	if t.minRejects < 1 {
		t.minRejects = 1
	}
	if t.minAccounts < 1 {
		t.minAccounts = 1
	}
	if t.window < time.Second {
		t.window = time.Second
	}
	if t.cooldown < time.Second {
		t.cooldown = time.Second
	}
	return t
}

func envInt(name string, def int) int {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

const maxTrackedRejects = 1024

// RecordProofRejected records a rejected proof.
func (t *HealthTracker) RecordProofRejected(accountID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	t.rejects = append(t.rejects, rejectEvent{at: now, accountID: accountID})
	t.pruneLocked(now)
	if len(t.rejects) > maxTrackedRejects {
		excess := len(t.rejects) - maxTrackedRejects
		copy(t.rejects, t.rejects[excess:])
		for i := maxTrackedRejects; i < len(t.rejects); i++ {
			t.rejects[i] = rejectEvent{}
		}
		t.rejects = t.rejects[:maxTrackedRejects]
	}
	accounts := map[string]bool{}
	for _, e := range t.rejects {
		accounts[e.accountID] = true
	}
	if len(t.rejects) >= t.minRejects && len(accounts) >= t.minAccounts {
		t.degradedUntil = now.Add(t.cooldown)
		ts := now
		t.lastTrip = &ts
		t.lastTripAccounts = len(accounts)
		t.lastTripRejects = len(t.rejects)
		// Clear consumed rejection events so a single reject right after
		// cooldown expires cannot immediately re-trip on stale pre-trip history.
		clear(t.rejects)
		t.rejects = t.rejects[:0]
	}
}

// RecordProofAccepted clears the breaker.
func (t *HealthTracker) RecordProofAccepted(accountID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.rejects)
	t.rejects = nil
	t.degradedUntil = time.Time{}
}

// IsDegraded reports whether the breaker is open.
func (t *HealthTracker) IsDegraded() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return time.Now().Before(t.degradedUntil)
}

// CooldownRemaining returns seconds until the breaker closes.
func (t *HealthTracker) CooldownRemaining() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cooldownRemainingLocked(time.Now())
}

// StateSummary returns the breaker status payload.
func (t *HealthTracker) StateSummary() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	t.pruneLocked(now)
	accounts := map[string]bool{}
	for _, e := range t.rejects {
		accounts[e.accountID] = true
	}
	var lastTrip any
	if t.lastTrip != nil {
		lastTrip = map[string]any{
			"accountsInvolved": t.lastTripAccounts,
			"rejects":          t.lastTripRejects,
			"ageSec":           int(now.Sub(*t.lastTrip).Seconds()),
		}
	}
	return map[string]any{
		"degraded":             now.Before(t.degradedUntil),
		"cooldownRemainingSec": t.cooldownRemainingLocked(now),
		"recentRejects":        len(t.rejects),
		"recentAccounts":       len(accounts),
		"tripThreshold": map[string]any{
			"rejects": t.minRejects, "accounts": t.minAccounts,
			"windowSec": int(t.window.Seconds()), "cooldownSec": int(t.cooldown.Seconds()),
		},
		"lastTrip": lastTrip,
	}
}

func (t *HealthTracker) cooldownRemainingLocked(now time.Time) int {
	if now.Before(t.degradedUntil) {
		return int(t.degradedUntil.Sub(now).Seconds()) + 1
	}
	return 0
}

func (t *HealthTracker) pruneLocked(now time.Time) {
	cutoff := now.Add(-t.window)
	kept := t.rejects[:0]
	for _, e := range t.rejects {
		if e.at.After(cutoff) {
			kept = append(kept, e)
		}
	}
	for i := len(kept); i < len(t.rejects); i++ {
		t.rejects[i] = rejectEvent{}
	}
	t.rejects = kept
}

// Default is the process-wide signer health tracker.
var Default = NewHealthTracker()
