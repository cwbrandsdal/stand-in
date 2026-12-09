package auth

import (
	"context"
	"strconv"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// claudeQuotaWindowSignal is one Claude window for test credentials: the used fraction and its reset.
type claudeQuotaWindowSignal struct {
	used    float64
	resetAt time.Time
}

func claudeQuotaTestAuth(id string, observedAt time.Time, windows map[string]claudeQuotaWindowSignal) *Auth {
	signals := make(map[string]string, len(windows)*2)
	for key, window := range windows {
		signals["Anthropic-Ratelimit-Unified-"+key+"-Utilization"] = strconv.FormatFloat(window.used, 'f', -1, 64)
		signals["Anthropic-Ratelimit-Unified-"+key+"-Reset"] = strconv.FormatInt(window.resetAt.Unix(), 10)
	}
	return &Auth{ID: id, Provider: "claude", Quota: QuotaState{Signals: signals, ObservedAt: observedAt}}
}

func rankedIDs(ranked []ResetRank) []string {
	ids := make([]string, 0, len(ranked))
	for _, rank := range ranked {
		ids = append(ids, rank.Auth.ID)
	}
	return ids
}

func TestRankAuthsByResetPrefersSoonestWeeklyReset(t *testing.T) {
	now := time.Date(2026, 11, 9, 23, 30, 0, 0, time.UTC)
	ultra := claudeQuotaTestAuth("ultra", now.Add(-time.Hour), map[string]claudeQuotaWindowSignal{
		"7d":    {used: 0.70, resetAt: now.Add(33 * time.Hour)},
		"7d_oi": {used: 0.05, resetAt: now.Add(33 * time.Hour)},
	})
	maxPlan := claudeQuotaTestAuth("max", now.Add(-10*time.Minute), map[string]claudeQuotaWindowSignal{
		"5h": {used: 0.01, resetAt: now.Add(4 * time.Hour)},
		"7d": {used: 0, resetAt: now.Add(155 * time.Hour)},
	})

	ranked := RankAuthsByReset([]*Auth{maxPlan, ultra}, "claude-opus-5-5", now)
	if got := rankedIDs(ranked); got[0] != "ultra" || got[1] != "max" {
		t.Fatalf("order = %v, want [ultra max]", got)
	}
	if ranked[0].DeadlineWindow != "7d" || !ranked[0].Deadline.Equal(now.Add(33*time.Hour).Truncate(time.Second)) {
		t.Fatalf("ultra deadline = %s %v, want weekly in 33h", ranked[0].DeadlineWindow, ranked[0].Deadline)
	}
	if ranked[0].RemainingPct != 30 {
		t.Fatalf("ultra remaining = %v, want 30", ranked[0].RemainingPct)
	}
	// The 5-hour window resets sooner, but leftover quota is only lost when the weekly window resets.
	if ranked[1].DeadlineWindow != "7d" {
		t.Fatalf("max deadline window = %q, want 7d", ranked[1].DeadlineWindow)
	}
}

func TestRankAuthsByResetMovesNearlyEmptyAccountsLast(t *testing.T) {
	now := time.Date(2026, 11, 9, 23, 30, 0, 0, time.UTC)
	almostSpent := claudeQuotaTestAuth("almost-spent", now, map[string]claudeQuotaWindowSignal{
		"7d": {used: 0.99, resetAt: now.Add(10 * time.Hour)},
	})
	shortCapped := claudeQuotaTestAuth("short-capped", now, map[string]claudeQuotaWindowSignal{
		"5h": {used: 0.995, resetAt: now.Add(time.Hour)},
		"7d": {used: 0.10, resetAt: now.Add(20 * time.Hour)},
	})
	fresh := claudeQuotaTestAuth("fresh", now, map[string]claudeQuotaWindowSignal{
		"7d": {used: 0.10, resetAt: now.Add(100 * time.Hour)},
	})
	apiKey := &Auth{ID: "api-key", Provider: "claude", Attributes: map[string]string{AttributeSource: "config:claude[0]"}}

	ranked := RankAuthsByReset([]*Auth{almostSpent, apiKey, shortCapped, fresh}, "", now)
	got := rankedIDs(ranked)
	want := []string{"fresh", "api-key", "short-capped", "almost-spent"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
	if ranked[2].Tier != ResetRankNearlyEmpty || ranked[2].LimitingWindow != "5h" {
		t.Fatalf("short-capped = tier %d window %q, want nearly empty on 5h", ranked[2].Tier, ranked[2].LimitingWindow)
	}
}

// After a restart the hub has no quota observations until each account answers once. An account that can
// report quota but has not yet goes first, so it is placed by its real reset from the next thread on.
func TestRankAuthsByResetTriesUnobservedAccountsFirst(t *testing.T) {
	now := time.Date(2026, 11, 9, 23, 55, 0, 0, time.UTC)
	observed := claudeQuotaTestAuth("observed", now, map[string]claudeQuotaWindowSignal{
		"5h": {used: 0.01, resetAt: now.Add(4 * time.Hour)},
		"7d": {used: 0.01, resetAt: now.Add(155 * time.Hour)},
	})
	restarted := &Auth{ID: "restarted", Provider: "claude", FileName: "auths/claude-restarted.json"}

	ranked := RankAuthsByReset([]*Auth{observed, restarted}, "", now)
	if got := rankedIDs(ranked); got[0] != "restarted" || ranked[0].Tier != ResetRankUnobserved {
		t.Fatalf("order = %v tier %d, want restarted first as unobserved", got, ranked[0].Tier)
	}
}

func TestRankAuthsByResetCarriesPassedResetForward(t *testing.T) {
	now := time.Date(2026, 11, 9, 23, 30, 0, 0, time.UTC)
	rolled := claudeQuotaTestAuth("rolled", now.Add(-48*time.Hour), map[string]claudeQuotaWindowSignal{
		"7d": {used: 0.90, resetAt: now.Add(-24 * time.Hour)},
	})
	soon := claudeQuotaTestAuth("soon", now, map[string]claudeQuotaWindowSignal{
		"7d": {used: 0.50, resetAt: now.Add(72 * time.Hour)},
	})

	ranked := RankAuthsByReset([]*Auth{rolled, soon}, "", now)
	if got := rankedIDs(ranked); got[0] != "soon" {
		t.Fatalf("order = %v, want soon first", got)
	}
	carried := ranked[1]
	if !carried.Estimated || carried.RemainingPct != 100 {
		t.Fatalf("rolled = estimated %v remaining %v, want an estimated full window", carried.Estimated, carried.RemainingPct)
	}
	if want := now.Add(-24 * time.Hour).Add(7 * 24 * time.Hour).Truncate(time.Second); !carried.Deadline.Equal(want) {
		t.Fatalf("rolled deadline = %v, want %v", carried.Deadline, want)
	}
}

func TestRankAuthsByResetHonorsModelSpecificWindows(t *testing.T) {
	now := time.Date(2026, 11, 9, 23, 30, 0, 0, time.UTC)
	fableSpent := claudeQuotaTestAuth("fable-spent", now, map[string]claudeQuotaWindowSignal{
		"7d":    {used: 0.20, resetAt: now.Add(10 * time.Hour)},
		"7d_oi": {used: 1, resetAt: now.Add(10 * time.Hour)},
	})
	other := claudeQuotaTestAuth("other", now, map[string]claudeQuotaWindowSignal{
		"7d": {used: 0.20, resetAt: now.Add(90 * time.Hour)},
	})

	if got := rankedIDs(RankAuthsByReset([]*Auth{other, fableSpent}, "claude-fable-5-2", now)); got[0] != "other" {
		t.Fatalf("fable order = %v, want other first", got)
	}
	if got := rankedIDs(RankAuthsByReset([]*Auth{other, fableSpent}, "claude-opus-5-5", now)); got[0] != "fable-spent" {
		t.Fatalf("opus order = %v, want fable-spent first", got)
	}
}

func TestResetAwareSelectorPicksSoonestAvailableReset(t *testing.T) {
	now := time.Now()
	soonest := claudeQuotaTestAuth("soonest", now, map[string]claudeQuotaWindowSignal{
		"7d": {used: 0.5, resetAt: now.Add(5 * time.Hour)},
	})
	later := claudeQuotaTestAuth("later", now, map[string]claudeQuotaWindowSignal{
		"7d": {used: 0.1, resetAt: now.Add(50 * time.Hour)},
	})
	selector := &ResetAwareSelector{}

	picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, []*Auth{later, soonest})
	if errPick != nil {
		t.Fatalf("Pick() error = %v", errPick)
	}
	if picked.ID != "soonest" {
		t.Fatalf("Pick() = %s, want soonest", picked.ID)
	}

	soonest.Disabled = true
	picked, errPick = selector.Pick(context.Background(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, []*Auth{later, soonest})
	if errPick != nil {
		t.Fatalf("Pick() with soonest disabled error = %v", errPick)
	}
	if picked.ID != "later" {
		t.Fatalf("Pick() with soonest disabled = %s, want later", picked.ID)
	}
}
