package insights

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// routingAccount is one credential in the order the hub tries for a new session.
type routingAccount struct {
	AuthID   string `json:"auth_id"`
	Label    string `json:"label"`
	FileName string `json:"file_name,omitempty"`
	Priority int    `json:"priority"`
	Disabled bool   `json:"disabled"`
	// BlockedUntil is set while the credential cools down after a limit or error.
	BlockedUntil int64 `json:"blocked_until,omitempty"`
	// Tier is "unobserved", "active", "unknown", "nearly_empty", "cooling" or "disabled".
	Tier             string  `json:"tier"`
	Deadline         int64   `json:"deadline,omitempty"`
	DeadlineWindow   string  `json:"deadline_window,omitempty"`
	RemainingPct     float64 `json:"remaining_pct"`
	Estimated        bool    `json:"estimated,omitempty"`
	LimitingWindow   string  `json:"limiting_window,omitempty"`
	LimitingResetsAt int64   `json:"limiting_resets_at,omitempty"`
	// ActiveSessions counts sessions that used the credential within the affinity TTL; they stay bound to it.
	ActiveSessions int64 `json:"active_sessions"`
}

type routingProvider struct {
	Provider string           `json:"provider"`
	Order    []routingAccount `json:"order"`
	// Next is the credential a new session goes to, when the strategy makes that predictable.
	Next string `json:"next,omitempty"`
}

type routingView struct {
	Now int64 `json:"now"`
	// Strategy is the selector placing new sessions: reset-aware, round-robin, weighted-round-robin,
	// fill-first or custom.
	Strategy        string            `json:"strategy"`
	SessionAffinity bool              `json:"session_affinity"`
	AffinityTTLMs   int64             `json:"affinity_ttl_ms,omitempty"`
	Providers       []routingProvider `json:"providers"`
}

func handleRouting(c *gin.Context) {
	svc := running(c)
	if svc == nil {
		return
	}
	manager := authManager.Load()
	if manager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth manager is not running"})
		return
	}
	now := time.Now().UTC()
	view := routingView{Now: now.UnixMilli()}
	view.Strategy, view.SessionAffinity, view.AffinityTTLMs = describeSelector(manager.Selector())
	activeWindow := time.Duration(view.AffinityTTLMs) * time.Millisecond
	if activeWindow <= 0 {
		activeWindow = time.Hour
	}
	active, errActive := svc.store.activeSessionsByAuth(c.Request.Context(), now.Add(-activeWindow))
	if errActive != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": errActive.Error()})
		return
	}
	view.Providers = routingProviders(manager.List(), view.Strategy, active, now)
	c.JSON(http.StatusOK, view)
}

// describeSelector names the strategy behind the manager's selector.
func describeSelector(selector coreauth.Selector) (strategy string, affinity bool, affinityTTLMs int64) {
	if wrapper, ok := selector.(*coreauth.SessionAffinitySelector); ok {
		affinity = true
		affinityTTLMs = wrapper.TTL().Milliseconds()
		selector = wrapper.Fallback()
	}
	switch selector.(type) {
	case *coreauth.ResetAwareSelector:
		strategy = "reset-aware"
	case nil, *coreauth.RoundRobinSelector:
		strategy = "round-robin"
	case *coreauth.WeightedRoundRobinSelector:
		strategy = "weighted-round-robin"
	case *coreauth.FillFirstSelector:
		strategy = "fill-first"
	default:
		strategy = "custom"
	}
	return strategy, affinity, affinityTTLMs
}

// routingProviders lists each quota-reporting provider's credentials in the order a new session would try
// them: the highest priority first, then soonest reset, with disabled and cooling credentials last.
func routingProviders(auths []*coreauth.Auth, strategy string, active map[string]int64, now time.Time) []routingProvider {
	byProvider := make(map[string][]*coreauth.Auth)
	for _, auth := range auths {
		if auth == nil || !coreauth.ProviderSupportsQuotaObservation(auth.Provider) {
			continue
		}
		byProvider[auth.Provider] = append(byProvider[auth.Provider], auth)
	}
	providers := make([]routingProvider, 0, len(byProvider))
	for provider, members := range byProvider {
		var usable []*coreauth.Auth
		var parked []routingAccount
		for _, auth := range members {
			if auth.Disabled || auth.Status == coreauth.StatusDisabled {
				parked = append(parked, routingEntry(auth, coreauth.ResetRank{Auth: auth}, "disabled", active, now))
				continue
			}
			if until := blockedUntil(auth, now); !until.IsZero() {
				entry := routingEntry(auth, coreauth.ResetRank{Auth: auth}, "cooling", active, now)
				entry.BlockedUntil = until.UnixMilli()
				parked = append(parked, entry)
				continue
			}
			usable = append(usable, auth)
		}
		out := routingProvider{Provider: provider, Order: make([]routingAccount, 0, len(members))}
		// Priority tiers come first, as in the selectors; within a tier the reset ranking decides.
		tiers := make(map[int][]*coreauth.Auth)
		var levels []int
		for _, auth := range usable {
			level := coreauth.AuthPriority(auth)
			if _, seen := tiers[level]; !seen {
				levels = append(levels, level)
			}
			tiers[level] = append(tiers[level], auth)
		}
		sort.Sort(sort.Reverse(sort.IntSlice(levels)))
		for _, level := range levels {
			for _, rank := range coreauth.RankAuthsByReset(tiers[level], "", now) {
				out.Order = append(out.Order, routingEntry(rank.Auth, rank, rankTier(rank.Tier), active, now))
			}
		}
		if len(out.Order) > 0 {
			switch strategy {
			case "reset-aware":
				out.Next = out.Order[0].AuthID
			case "fill-first":
				// Fill-first takes the lowest credential ID in the highest priority tier.
				top := tiers[levels[0]]
				first := top[0]
				for _, auth := range top[1:] {
					if auth.ID < first.ID {
						first = auth
					}
				}
				out.Next = first.ID
			}
		}
		sort.Slice(parked, func(i, j int) bool { return parked[i].Label < parked[j].Label })
		out.Order = append(out.Order, parked...)
		providers = append(providers, out)
	}
	sort.Slice(providers, func(i, j int) bool { return providers[i].Provider < providers[j].Provider })
	return providers
}

func routingEntry(auth *coreauth.Auth, rank coreauth.ResetRank, tier string, active map[string]int64, now time.Time) routingAccount {
	entry := routingAccount{
		AuthID:         auth.ID,
		Label:          accountLabel(auth),
		Priority:       coreauth.AuthPriority(auth),
		Disabled:       auth.Disabled || auth.Status == coreauth.StatusDisabled,
		Tier:           tier,
		DeadlineWindow: rank.DeadlineWindow,
		RemainingPct:   roundTenth(rank.RemainingPct),
		Estimated:      rank.Estimated,
		LimitingWindow: rank.LimitingWindow,
		ActiveSessions: active[auth.ID],
	}
	if auth.FileName != "" {
		entry.FileName = filepath.Base(auth.FileName)
	}
	if !rank.Deadline.IsZero() {
		entry.Deadline = rank.Deadline.UnixMilli()
	}
	if !rank.LimitingResetsAt.IsZero() {
		entry.LimitingResetsAt = rank.LimitingResetsAt.UnixMilli()
	}
	return entry
}

func rankTier(tier coreauth.ResetRankTier) string {
	switch tier {
	case coreauth.ResetRankUnobserved:
		return "unobserved"
	case coreauth.ResetRankActive:
		return "active"
	case coreauth.ResetRankNearlyEmpty:
		return "nearly_empty"
	}
	return "unknown"
}

// blockedUntil returns when a cooling credential becomes usable again, or zero when it is usable now.
func blockedUntil(auth *coreauth.Auth, now time.Time) time.Time {
	until := time.Time{}
	if auth.Unavailable && auth.NextRetryAfter.After(now) {
		until = auth.NextRetryAfter
	}
	if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now) && auth.Quota.NextRecoverAt.After(until) {
		until = auth.Quota.NextRecoverAt
	}
	return until
}

func roundTenth(value float64) float64 {
	return float64(int64(value*10+0.5)) / 10
}

// activeSessionsByAuth counts the sessions each credential served since the given time.
func (s *Store) activeSessionsByAuth(ctx context.Context, since time.Time) (map[string]int64, error) {
	rows, errQuery := s.db.QueryContext(ctx, `SELECT auth_id, COUNT(DISTINCT session_id) FROM requests
		WHERE ts_ms >= ? AND session_id <> '' AND failed = 0 AND auth_id <> '' GROUP BY auth_id`, since.UnixMilli())
	if errQuery != nil {
		return nil, fmt.Errorf("insights: active sessions: %w", errQuery)
	}
	out := make(map[string]int64)
	for rows.Next() {
		var authID string
		var count int64
		if errScan := rows.Scan(&authID, &count); errScan != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("insights: scan active sessions: %w", errScan)
		}
		out[authID] = count
	}
	return out, closeRows(rows)
}
