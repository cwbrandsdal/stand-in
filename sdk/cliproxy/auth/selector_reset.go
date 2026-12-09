package auth

import (
	"context"
	"sort"
	"strings"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// ResetAwareSelector sends new work to the credential whose quota resets soonest, so allowance that
// would otherwise expire unused is spent first. A credential stays first until it is nearly empty or
// cools down after a limit, and the next soonest reset takes over.
//
// It only decides where new work goes: with session affinity enabled, a bound session keeps its
// credential, and its prompt cache, until that credential fails or the binding expires.
type ResetAwareSelector struct{}

// resetAwareNearlyEmptyPct is the remaining share below which a window counts as spent. Routing new work
// to it would mostly produce a limit error and move the session again.
const resetAwareNearlyEmptyPct = 2.0

// ResetRankTier orders groups of credentials in reset-aware routing.
type ResetRankTier int

const (
	// ResetRankUnobserved can report quota but has not since the hub started (quota observations are kept in
	// memory) or since it was added. It goes first: one response tells where it stands, and weekly windows
	// run on a fixed schedule, so an idle account loses allowance too.
	ResetRankUnobserved ResetRankTier = iota
	// ResetRankActive has quota left in a window with a known reset.
	ResetRankActive
	// ResetRankUnknown never reports quota, such as an API key from the configuration.
	ResetRankUnknown
	// ResetRankNearlyEmpty has a window with almost nothing left.
	ResetRankNearlyEmpty
)

// ResetRank explains where one credential stands in reset-aware routing.
type ResetRank struct {
	Auth *Auth
	Tier ResetRankTier
	// Deadline is when the window whose leftover quota expires first resets; zero when unknown.
	Deadline time.Time
	// DeadlineWindow is the key of the window behind Deadline.
	DeadlineWindow string
	// RemainingPct is the share left of that window.
	RemainingPct float64
	// Estimated reports that Deadline was carried forward from a reset that has already passed.
	Estimated bool
	// LimitingWindow names the nearly empty window for ResetRankNearlyEmpty, and LimitingResetsAt is when
	// it refills; the nearly empty credential that refills first is tried first.
	LimitingWindow   string
	LimitingResetsAt time.Time
}

// Pick returns the available credential with the soonest quota reset.
func (s *ResetAwareSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	_ = opts
	now := time.Now()
	available, errAvailable := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if errAvailable != nil {
		return nil, errAvailable
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	ranked := RankAuthsByReset(available, model, now)
	if len(ranked) == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no auth candidates"}
	}
	return ranked[0].Auth, nil
}

// RankAuthsByReset orders credentials for reset-aware routing: credentials that can report quota but have
// not yet come first, then credentials with quota left, soonest reset first; then credentials that never
// report quota; then nearly empty ones. Ties prefer more remaining quota, then the credential ID, so the
// order is stable.
//
// The deadline comes from windows that span at least a day (Claude's weekly windows), because quota
// left in them at the reset is lost for good. A model-specific window counts only for its model. A
// reset that has already passed is carried forward by the window length, since weekly windows recur on
// a fixed schedule, and the window is then treated as unused.
func RankAuthsByReset(auths []*Auth, model string, now time.Time) []ResetRank {
	ranked := make([]ResetRank, 0, len(auths))
	for _, auth := range auths {
		if auth != nil {
			ranked = append(ranked, rankAuthByReset(auth, model, now))
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.Tier != b.Tier {
			return a.Tier < b.Tier
		}
		if a.Tier == ResetRankNearlyEmpty && !a.LimitingResetsAt.Equal(b.LimitingResetsAt) {
			switch {
			case a.LimitingResetsAt.IsZero():
				return false
			case b.LimitingResetsAt.IsZero():
				return true
			}
			return a.LimitingResetsAt.Before(b.LimitingResetsAt)
		}
		if !a.Deadline.Equal(b.Deadline) {
			switch {
			case a.Deadline.IsZero():
				return false
			case b.Deadline.IsZero():
				return true
			}
			// Resets within a minute of each other are the same deadline for routing purposes.
			if gap := a.Deadline.Sub(b.Deadline); gap < -time.Minute || gap > time.Minute {
				return a.Deadline.Before(b.Deadline)
			}
		}
		if a.RemainingPct != b.RemainingPct {
			return a.RemainingPct > b.RemainingPct
		}
		return a.Auth.ID < b.Auth.ID
	})
	return ranked
}

func rankAuthByReset(auth *Auth, model string, now time.Time) ResetRank {
	rank := ResetRank{Auth: auth, Tier: ResetRankUnknown}
	windows := AuthQuotaWindows(auth)
	if len(windows) == 0 && authReportsQuota(auth) {
		rank.Tier = ResetRankUnobserved
		return rank
	}
	var longest, shortest *ResetRank
	for _, window := range windows {
		if strings.Contains(window.Key, ":") || !quotaWindowAppliesToModel(window.Key, model) {
			continue
		}
		resetsAt, used, estimated := effectiveQuotaWindow(window, now)
		remaining := 100 - used
		if remaining < 0 {
			remaining = 0
		}
		if remaining < resetAwareNearlyEmptyPct {
			// With several spent windows the credential is usable again only when the last of them refills.
			if rank.Tier != ResetRankNearlyEmpty || resetsAt.After(rank.LimitingResetsAt) {
				rank.Tier = ResetRankNearlyEmpty
				rank.LimitingWindow = window.Key
				rank.LimitingResetsAt = resetsAt
			}
			continue
		}
		if resetsAt.IsZero() {
			continue
		}
		candidate := ResetRank{Deadline: resetsAt, DeadlineWindow: window.Key, RemainingPct: remaining, Estimated: estimated}
		target := &shortest
		if window.WindowMinutes >= 24*60 {
			target = &longest
		}
		if *target == nil || candidate.Deadline.Before((*target).Deadline) {
			copied := candidate
			*target = &copied
		}
	}
	// Leftover quota is lost when a long window resets. A credential that reports only short windows is
	// judged by those instead.
	best := longest
	if best == nil {
		best = shortest
	}
	if best != nil {
		rank.Deadline = best.Deadline
		rank.DeadlineWindow = best.DeadlineWindow
		rank.RemainingPct = best.RemainingPct
		rank.Estimated = best.Estimated
		if rank.Tier == ResetRankUnknown {
			rank.Tier = ResetRankActive
		}
	}
	return rank
}

// authReportsQuota reports whether responses for the credential carry subscription quota windows: signed-in
// accounts of a provider that sends them. API keys from the configuration never do.
func authReportsQuota(auth *Auth) bool {
	return ProviderSupportsQuotaObservation(auth.Provider) && auth.AuthSourceKind() != AuthSourceConfig
}

// effectiveQuotaWindow returns a window's next reset and used share at now. A window whose reset has passed
// since it was observed has restarted unused; its next reset follows one window length later.
func effectiveQuotaWindow(window QuotaWindow, now time.Time) (time.Time, float64, bool) {
	resetsAt := window.ResetsAt
	if resetsAt.IsZero() || resetsAt.After(now) {
		return resetsAt, window.UsedPct, false
	}
	if window.WindowMinutes <= 0 {
		return time.Time{}, 0, false
	}
	length := time.Duration(window.WindowMinutes) * time.Minute
	periods := now.Sub(resetsAt)/length + 1
	return resetsAt.Add(periods * length), 0, true
}

// quotaWindowAppliesToModel reports whether a window limits the given model. Claude reports model-specific
// windows as "<window>_<family>", such as "7d_oi" for Fable and "7d_opus"; plain windows limit every model.
func quotaWindowAppliesToModel(key, model string) bool {
	_, family, hasFamily := strings.Cut(key, "_")
	if !hasFamily {
		return true
	}
	model = strings.ToLower(model)
	switch family {
	case "oi":
		return strings.Contains(model, "fable") || strings.Contains(model, "mythos")
	case "opus", "sonnet", "haiku":
		return strings.Contains(model, family)
	}
	return false
}
