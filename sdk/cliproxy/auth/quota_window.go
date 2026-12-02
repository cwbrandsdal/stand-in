package auth

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// QuotaWindow is one usage window a provider reports for a credential, such as Claude's 5-hour,
// weekly and model-specific weekly windows, normalized from passive response headers.
type QuotaWindow struct {
	// Key identifies the window across accounts of the same provider (e.g. "5h", "7d", "7d_oi").
	Key string `json:"key"`
	// Label is a human readable window name.
	Label string `json:"label"`
	// UsedPct is the consumed share of the window in percent (0-100, may exceed 100).
	UsedPct float64 `json:"used_pct"`
	// ResetsAt is when the window resets; zero when unknown.
	ResetsAt time.Time `json:"-"`
	// WindowMinutes is the window length when known.
	WindowMinutes int64 `json:"window_minutes,omitempty"`
	// Status is the provider-reported window status when available.
	Status string `json:"status,omitempty"`
	// ObservedAt is when the signal snapshot was observed.
	ObservedAt time.Time `json:"-"`
}

const (
	claudeQuotaSignalPrefix = "Anthropic-Ratelimit-Unified-"
	codexQuotaSignalPrefix  = "X-Codex-"
	// retiredQuotaWindowGap is how long a window may go unreported while the same account's other windows keep
	// arriving before it counts as gone. Anthropic removed the 5-hour window for verified Claude Ultra accounts
	// from 30 October 2026, for example; without this its last observation would linger as a current window.
	retiredQuotaWindowGap = 6 * time.Hour
)

// QuotaWindowRetired reports whether a window last observed at lastSeen, resetting at resetsAt, is no longer
// reported, given the newest observation of any of the account's windows. A window whose period has not
// ended yet is kept: model-specific windows only arrive with requests for that model.
func QuotaWindowRetired(lastSeen, resetsAt, newest time.Time) bool {
	if newest.Sub(lastSeen) <= retiredQuotaWindowGap {
		return false
	}
	return resetsAt.IsZero() || !resetsAt.After(newest)
}

// ParseQuotaWindows converts one passive quota signal snapshot into normalized windows.
func ParseQuotaWindows(provider string, signals map[string]string, observedAt time.Time) []QuotaWindow {
	if len(signals) == 0 {
		return nil
	}
	canonical := make(map[string]string, len(signals))
	for key, value := range signals {
		canonical[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	var windows []QuotaWindow
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude":
		windows = parseClaudeQuotaWindows(canonical, observedAt)
	case "codex":
		windows = parseCodexQuotaWindows(canonical, observedAt)
	default:
		return nil
	}
	sortQuotaWindows(windows)
	return windows
}

// AuthQuotaWindows merges a credential's auth-level and model-level quota snapshots, keeping the newest
// observation per window and leaving out windows the provider no longer reports (see QuotaWindowRetired).
func AuthQuotaWindows(auth *Auth) []QuotaWindow {
	if auth == nil {
		return nil
	}
	merged := make(map[string]QuotaWindow)
	add := func(quota QuotaState) {
		for _, window := range ParseQuotaWindows(auth.Provider, quota.Signals, quota.ObservedAt) {
			if existing, ok := merged[window.Key]; ok && !window.ObservedAt.After(existing.ObservedAt) {
				continue
			}
			merged[window.Key] = window
		}
	}
	add(auth.Quota)
	for _, state := range auth.ModelStates {
		if state != nil {
			add(state.Quota)
		}
	}
	var newest time.Time
	for _, window := range merged {
		if window.ObservedAt.After(newest) {
			newest = window.ObservedAt
		}
	}
	windows := make([]QuotaWindow, 0, len(merged))
	for _, window := range merged {
		if QuotaWindowRetired(window.ObservedAt, window.ResetsAt, newest) {
			continue
		}
		windows = append(windows, window)
	}
	sortQuotaWindows(windows)
	return windows
}

func parseClaudeQuotaWindows(signals map[string]string, observedAt time.Time) []QuotaWindow {
	prefix := strings.ToLower(claudeQuotaSignalPrefix)
	const suffix = "-utilization"
	var windows []QuotaWindow
	for key, value := range signals {
		rest := strings.TrimPrefix(key, prefix)
		if rest == key || !strings.HasSuffix(rest, suffix) {
			continue
		}
		windowID := strings.TrimSuffix(rest, suffix)
		if windowID == "" || strings.Contains(windowID, "-") {
			continue
		}
		utilization, errParse := strconv.ParseFloat(value, 64)
		if errParse != nil || utilization < 0 {
			continue
		}
		window := QuotaWindow{
			Key:           windowID,
			Label:         QuotaWindowLabel("claude", windowID),
			UsedPct:       roundQuotaPct(utilization * 100),
			Status:        signals[prefix+windowID+"-status"],
			WindowMinutes: claudeQuotaWindowMinutes(windowID),
			ObservedAt:    observedAt,
		}
		if resetsAt, ok := parseQuotaUnixSeconds(signals[prefix+windowID+"-reset"]); ok {
			window.ResetsAt = resetsAt
		}
		windows = append(windows, window)
	}
	return windows
}

func parseCodexQuotaWindows(signals map[string]string, observedAt time.Time) []QuotaWindow {
	prefix := strings.ToLower(codexQuotaSignalPrefix)
	var windows []QuotaWindow
	for key, value := range signals {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		var slot string
		switch {
		case strings.HasSuffix(key, "primary-used-percent"):
			slot = "primary"
		case strings.HasSuffix(key, "secondary-used-percent"):
			slot = "secondary"
		default:
			continue
		}
		base := strings.TrimSuffix(key, slot+"-used-percent")
		namespace := strings.TrimSuffix(strings.TrimPrefix(base, prefix), "-")
		used, errParse := strconv.ParseFloat(value, 64)
		if errParse != nil || used < 0 {
			continue
		}
		minutes, _ := strconv.ParseInt(signals[base+slot+"-window-minutes"], 10, 64)
		if minutes <= 0 && used == 0 {
			// Plans with a single window still send the other slot's headers, as 0% with no window length.
			continue
		}
		window := QuotaWindow{
			UsedPct:       roundQuotaPct(used),
			WindowMinutes: minutes,
			ObservedAt:    observedAt,
		}
		if resetsAt, ok := parseQuotaUnixSeconds(signals[base+slot+"-reset-at"]); ok {
			window.ResetsAt = resetsAt
		} else if after, errAfter := strconv.ParseInt(signals[base+slot+"-reset-after-seconds"], 10, 64); errAfter == nil && after >= 0 && !observedAt.IsZero() {
			window.ResetsAt = observedAt.Add(time.Duration(after) * time.Second)
		}
		windowID := codexQuotaWindowID(slot, minutes)
		window.Key = windowID
		window.Label = quotaDurationLabel(windowID)
		if namespace != "" {
			window.Key = namespace + ":" + windowID
			name := signals[base+"limit-name"]
			if name == "" {
				name = namespace
			}
			window.Label = name + " " + strings.ToLower(window.Label)
		}
		windows = append(windows, window)
	}
	return windows
}

func codexQuotaWindowID(slot string, minutes int64) string {
	switch minutes {
	case 300:
		return "5h"
	case 10080:
		return "7d"
	case 0:
		return slot
	}
	if minutes%1440 == 0 {
		return strconv.FormatInt(minutes/1440, 10) + "d"
	}
	if minutes%60 == 0 {
		return strconv.FormatInt(minutes/60, 10) + "h"
	}
	return strconv.FormatInt(minutes, 10) + "m"
}

// QuotaWindowLabel names a window key, including keys that only exist in stored history.
func QuotaWindowLabel(provider, key string) string {
	if strings.EqualFold(strings.TrimSpace(provider), "claude") {
		base, model, hasModel := strings.Cut(key, "_")
		label := quotaDurationLabel(base)
		if !hasModel {
			return label
		}
		switch model {
		case "oi":
			return label + " Fable"
		case "opus":
			return label + " Opus"
		case "sonnet":
			return label + " Sonnet"
		}
		return label + " " + model
	}
	if namespace, rest, ok := strings.Cut(key, ":"); ok {
		return namespace + " " + strings.ToLower(quotaDurationLabel(rest))
	}
	return quotaDurationLabel(key)
}

func claudeQuotaWindowMinutes(windowID string) int64 {
	base, _, _ := strings.Cut(windowID, "_")
	switch base {
	case "5h":
		return 300
	case "7d":
		return 10080
	}
	return 0
}

func quotaDurationLabel(windowID string) string {
	switch windowID {
	case "5h":
		return "5-hour"
	case "7d":
		return "Weekly"
	case "primary":
		return "Primary"
	case "secondary":
		return "Secondary"
	}
	return windowID
}

// QuotaWindowSortKey orders short windows first, then weekly, then model-specific and namespaced windows.
func QuotaWindowSortKey(key string) string {
	rank := "9"
	switch {
	case key == "5h":
		rank = "0"
	case key == "7d":
		rank = "1"
	case strings.HasPrefix(key, "7d_"):
		rank = "2"
	case !strings.Contains(key, ":"):
		rank = "3"
	}
	return rank + key
}

func sortQuotaWindows(windows []QuotaWindow) {
	sort.Slice(windows, func(i, j int) bool { return QuotaWindowSortKey(windows[i].Key) < QuotaWindowSortKey(windows[j].Key) })
}

func parseQuotaUnixSeconds(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	seconds, errParse := strconv.ParseInt(raw, 10, 64)
	if errParse != nil || seconds <= 0 {
		return time.Time{}, false
	}
	return time.Unix(seconds, 0).UTC(), true
}

func roundQuotaPct(value float64) float64 {
	return float64(int64(value*100+0.5)) / 100
}
