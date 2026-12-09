package insights

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// CacheReport describes prompt cache use: how much input came from the cache and how long the cache entries
// written were meant to live. Claude keeps an entry 5 minutes by default or 1 hour on request; every read
// restarts the timer.
type CacheReport struct {
	// Since is when requests started recording cache writes by lifetime; From is clamped to it.
	Since    int64      `json:"since"`
	From     int64      `json:"from"`
	To       int64      `json:"to"`
	Totals   Totals     `json:"totals"`
	ByClient []GroupRow `json:"by_client"`
	ByModel  []GroupRow `json:"by_model"`
}

func handleCache(c *gin.Context) {
	svc := running(c)
	if svc == nil {
		return
	}
	from, to, ok := parseRange(c)
	if !ok {
		return
	}
	report, errReport := svc.store.cacheReport(c.Request.Context(), from, to)
	if errReport != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": errReport.Error()})
		return
	}
	c.JSON(http.StatusOK, report)
}

func (s *Store) cacheReport(ctx context.Context, from, to time.Time) (*CacheReport, error) {
	raw, errMeta := s.metaValue(ctx, metaCacheTTLSince)
	if errMeta != nil {
		return nil, errMeta
	}
	since, _ := strconv.ParseInt(raw, 10, 64)
	fromMs, toMs := from.UnixMilli(), to.UnixMilli()
	if since > fromMs {
		fromMs = since
	}
	out := &CacheReport{Since: since, From: fromMs, To: toMs}
	if fromMs >= toMs {
		return out, nil
	}
	var latency, ttft sql.NullFloat64
	row := s.db.QueryRowContext(ctx, `SELECT `+totalsColumns+` FROM requests WHERE ts_ms >= ? AND ts_ms < ?`, fromMs, toMs)
	if errScan := row.Scan(totalsTargets(&out.Totals, &latency, &ttft)...); errScan != nil {
		return nil, fmt.Errorf("insights: cache totals: %w", errScan)
	}
	finishTotals(&out.Totals, latency, ttft)
	var errGroup error
	if out.ByClient, errGroup = s.groupBy(ctx, fromMs, toMs, []string{"client_ip", "client_kind", "api_key_label"}, func(r *GroupRow) []any {
		return []any{&r.ClientIP, &r.ClientKind, &r.APIKeyLabel}
	}); errGroup != nil {
		return nil, errGroup
	}
	if out.ByModel, errGroup = s.groupBy(ctx, fromMs, toMs, []string{"provider", "model"}, func(r *GroupRow) []any {
		return []any{&r.Provider, &r.Model}
	}); errGroup != nil {
		return nil, errGroup
	}
	return out, nil
}
