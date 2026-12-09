package insights

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// agyUsageSample is `agy usage --json` from Antigravity CLI 1.5.27 on a Google AI Ultra account.
const agyUsageSample = `{
  "conversation_id": "",
  "status": "SUCCESS",
  "response": "Gemini Models\tWeekly Limit Remaining\t95%\t2026-12-12T21:57:19Z\n",
  "duration_seconds": 0,
  "num_turns": 0,
  "usage": {"input_tokens": 0, "output_tokens": 0, "thinking_tokens": 0, "cache_read_tokens": 0, "total_tokens": 0},
  "command": {
    "name": "usage",
    "data": {
      "description": "Within each group, models share a weekly limit and a 5-hour limit.",
      "groups": [
        {
          "name": "Gemini Models",
          "description": "Models within this group: Gemini 4 Neon, Gemini 4 Carbon",
          "buckets": [
            {"id": "gemini-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.9518502354621887, "reset_time": "2026-12-12T21:57:19Z"},
            {"id": "gemini-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 0.9984328746795654, "reset_time": "2026-12-10T02:20:00Z"}
          ]
        },
        {
          "name": "Claude and GPT models",
          "description": "Models within this group: Claude Opus 5.5, Claude Sonnet 5.5",
          "buckets": [
            {"id": "3p-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 1},
            {"id": "3p-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 1}
          ]
        }
      ]
    }
  }
}`

func TestParseAgyUsage(t *testing.T) {
	now := time.Date(2026, 12, 9, 21, 40, 0, 0, time.UTC)
	windows, errParse := parseAgyUsage([]byte(agyUsageSample), now)
	if errParse != nil {
		t.Fatalf("parse: %v", errParse)
	}
	type want struct {
		key, label string
		used       float64
		minutes    int64
		resets     string
	}
	expected := []want{
		{"5h", "Gemini 5-hour", 0.16, 300, "2026-12-10T02:20:00Z"},
		{"7d", "Gemini weekly", 4.81, 10080, "2026-12-12T21:57:19Z"},
		{"3p:5h", "Claude and GPT 5-hour", 0, 300, ""},
		{"3p:7d", "Claude and GPT weekly", 0, 10080, ""},
	}
	if len(windows) != len(expected) {
		t.Fatalf("windows = %+v", windows)
	}
	for i, w := range expected {
		got := windows[i]
		resets := ""
		if !got.ResetsAt.IsZero() {
			resets = got.ResetsAt.Format(time.RFC3339)
		}
		if got.Key != w.key || got.Label != w.label || !near(got.UsedPct, w.used) || got.WindowMinutes != w.minutes || resets != w.resets || !got.ObservedAt.Equal(now) {
			t.Fatalf("window %d = %+v, want %+v", i, got, w)
		}
		// Stored history labels the same keys the same way.
		if label := windowLabel(agyProvider, got.Key); label != w.label {
			t.Fatalf("history label for %s = %q, want %q", got.Key, label, w.label)
		}
	}
}

func TestParseAgyUsageFailures(t *testing.T) {
	now := time.Now().UTC()
	for name, output := range map[string]string{
		"error status":  `{"status":"ERROR","response":"Authentication failed.\nSign in again."}`,
		"other command": `{"status":"SUCCESS","command":{"name":"model","data":{}}}`,
		"no windows":    `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h"}]}]}}}`,
		"not json":      `Error: Please sign in to view account usage.`,
	} {
		if windows, errParse := parseAgyUsage([]byte(output), now); errParse == nil {
			t.Fatalf("%s: parsed %+v", name, windows)
		} else if name == "error status" && errParse.Error() != "agy usage: Authentication failed." {
			t.Fatalf("%s: error = %v", name, errParse)
		}
	}
}

func TestAgyEnvKeepsHubSecretsOut(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("HOME", "/var/lib/hub")
	t.Setenv("MANAGEMENT_PASSWORD", "secret")
	t.Setenv("INSIGHTS_LUNA_TOKEN", "secret")
	t.Setenv("SSH_CONNECTION", "192.168.1.10 50000 192.168.1.60 22")
	env := strings.Join(agyEnv("/opt/cliproxyapi/agy"), "\n")
	if !strings.Contains(env, "PATH=/usr/bin:/bin") || !strings.Contains(env, "HOME=/opt/cliproxyapi/agy") {
		t.Fatalf("env = %q", env)
	}
	for _, leaked := range []string{"secret", "SSH_CONNECTION", "/var/lib/hub"} {
		if strings.Contains(env, leaked) {
			t.Fatalf("env carries %s: %q", leaked, env)
		}
	}
}

func TestAgyConfigFromEnv(t *testing.T) {
	t.Setenv("INSIGHTS_AGY_PATH", "")
	if _, ok := agyConfigFromEnv(); ok {
		t.Fatal("configured without INSIGHTS_AGY_PATH")
	}
	t.Setenv("INSIGHTS_AGY_PATH", "/opt/cliproxyapi/agy/.local/bin/agy")
	t.Setenv("INSIGHTS_AGY_INTERVAL", "10s")
	cfg, ok := agyConfigFromEnv()
	if !ok || cfg.interval != defaultAgyInterval || cfg.label != "Antigravity" {
		t.Fatalf("cfg = %+v", cfg)
	}
	t.Setenv("INSIGHTS_AGY_INTERVAL", "2m")
	if cfg, _ = agyConfigFromEnv(); cfg.interval != 2*time.Minute {
		t.Fatalf("interval = %s", cfg.interval)
	}
}

// The Antigravity account flows through sampling, the quota page, the overview and alerts like a hub
// credential, and a failed read keeps the last windows with the error as the account's status.
func TestAgyAccountOnInsightsPages(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	store := openTestStore(t)
	svc := &Service{store: store, last: make(map[string]storedSample)}
	previous := current.Swap(svc)
	defer current.Store(previous)
	SetAuthManager(coreauth.NewManager(nil, nil, nil))

	now := time.Now().UTC().Truncate(time.Second)
	resets := now.Add(3 * 24 * time.Hour)
	output := strings.NewReplacer(
		"0.9518502354621887", "0.4", // 60% of the weekly window used
		"2026-12-12T21:57:19Z", resets.Format(time.RFC3339),
		"2026-12-10T02:20:00Z", now.Add(2*time.Hour).Format(time.RFC3339),
	).Replace(agyUsageSample)
	runs := 0
	restore := agyUsageRunner
	defer func() { agyUsageRunner = restore }()
	agyUsageRunner = func(context.Context, agyConfig) ([]byte, error) {
		runs++
		if runs > 1 {
			return nil, errors.New("agy usage: Please sign in to view account usage.")
		}
		return []byte(output), nil
	}
	cfg := agyConfig{label: "me@example.com", plan: "ultra"}

	// The weekly window was at 30% six hours ago (the burn lookback): 5%/h runs out in 8h, long before the reset.
	if errInsert := store.insertQuotaSamples(ctx, []quotaRow{{TS: now.Add(-7 * time.Hour), AuthID: agyAuthID, Provider: agyProvider, WindowKey: "7d", UsedPct: 30, ResetsAt: resets, WindowMinutes: 10080}}); errInsert != nil {
		t.Fatalf("insert quota: %v", errInsert)
	}
	svc.readAgy(ctx, cfg, now)
	svc.sampleQuotas(ctx, now)
	if got := countQuotaSamples(t, store); got != 5 {
		t.Fatalf("samples = %d, want the seeded one plus four windows", got)
	}

	overview, errOverview := svc.overview(ctx, now)
	if errOverview != nil {
		t.Fatalf("overview: %v", errOverview)
	}
	if len(overview.Accounts) != 1 {
		t.Fatalf("overview accounts = %+v", overview.Accounts)
	}
	account := overview.Accounts[0]
	if account.Provider != agyProvider || account.Source != agySource || account.Label != "me@example.com" || account.Plan != "ultra" || account.State != "available" {
		t.Fatalf("overview account = %+v", account)
	}
	var weekly *OverviewWindow
	for i := range account.Windows {
		if account.Windows[i].Key == "7d" {
			weekly = &account.Windows[i]
		}
	}
	if weekly == nil || !near(weekly.UsedPct, 60) || weekly.RunsOutAt == 0 || !near(weekly.BurnPerHour, 5) {
		t.Fatalf("weekly = %+v", weekly)
	}

	alerts := svc.liveQuotaAlerts(ctx, defaultAlertSettings(), now)
	if len(alerts) != 1 || alerts[0].Kind != alertProjection || alerts[0].AuthID != agyAuthID || !strings.HasPrefix(alerts[0].Title, "Antigravity gemini weekly") {
		t.Fatalf("alerts = %+v", alerts)
	}

	svc.readAgy(ctx, cfg, now.Add(5*time.Minute))
	svc.sampleQuotas(ctx, now.Add(5*time.Minute))
	if got := countQuotaSamples(t, store); got != 5 {
		t.Fatalf("a failed read stored samples: %d", got)
	}

	engine := gin.New()
	RegisterRoutes(engine.Group("/v8/management"))
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/insights/quota", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("quota = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Accounts     []accountView     `json:"accounts"`
		WindowLabels map[string]string `json:"window_labels"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &body); errDecode != nil {
		t.Fatalf("decode: %v", errDecode)
	}
	if len(body.Accounts) != 1 {
		t.Fatalf("quota accounts = %+v", body.Accounts)
	}
	view := body.Accounts[0]
	if view.AuthID != agyAuthID || view.Source != agySource || !view.Present || view.Status != "error" ||
		view.StatusMessage != "agy usage: Please sign in to view account usage." || len(view.Windows) != 4 {
		t.Fatalf("quota account = %+v", view)
	}
	if body.WindowLabels["antigravity|3p:7d"] != "Claude and GPT weekly" {
		t.Fatalf("labels = %+v", body.WindowLabels)
	}
}
