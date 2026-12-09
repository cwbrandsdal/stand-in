package insights

import (
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// QuotaWindow is one normalized quota window parsed from passive upstream signals. Routing reads the same
// windows (see coreauth.RankAuthsByReset), so the parser lives with the auth manager.
type QuotaWindow = coreauth.QuotaWindow

// retiredWindowGap mirrors coreauth.QuotaWindowRetired: how long a window may go unreported while the
// account's other windows keep arriving before it counts as gone.
const retiredWindowGap = 6 * time.Hour

func windowRetired(lastSeen, resetsAt, newest time.Time) bool {
	return coreauth.QuotaWindowRetired(lastSeen, resetsAt, newest)
}

func parseQuotaWindows(provider string, signals map[string]string, observedAt time.Time) []QuotaWindow {
	return coreauth.ParseQuotaWindows(provider, signals, observedAt)
}

// windowsForAuth merges auth-level and model-level quota snapshots, keeping the newest observation per window
// and leaving out windows the provider no longer reports.
func windowsForAuth(auth *coreauth.Auth) []QuotaWindow {
	return coreauth.AuthQuotaWindows(auth)
}

// windowSortKey orders short windows first, then weekly, then model-specific and namespaced windows.
func windowSortKey(key string) string {
	return coreauth.QuotaWindowSortKey(key)
}

// windowLabel names a window key, including keys that only exist in history.
func windowLabel(provider, key string) string {
	if provider == agyProvider {
		return agyWindowLabel(key)
	}
	return coreauth.QuotaWindowLabel(provider, key)
}

// recordsQuota reports whether the pages show quota for a provider: the providers whose responses carry quota
// signals, plus Antigravity, read from its CLI.
func recordsQuota(provider string) bool {
	return coreauth.ProviderSupportsQuotaObservation(provider) || provider == agyProvider
}
