package insights

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Antigravity quota comes from the official Antigravity CLI. When INSIGHTS_AGY_PATH names the agy binary, the hub
// runs `agy usage --json` on a timer and records the windows it prints as one quota-only account. The CLI keeps
// its own Google sign-in: the hub never reads that token, never routes Antigravity traffic and never sends a
// prompt through the CLI. Antigravity's terms allow running the unmodified CLI headless, but not using its
// credentials in other software, so the hub does not call Google's quota endpoint itself.

const (
	agyProvider = "antigravity"
	agyAuthID   = "antigravity-cli"
	// agySource marks accounts read from the Antigravity CLI rather than from the hub's own credentials.
	agySource          = "agy"
	defaultAgyInterval = 5 * time.Minute
	minAgyInterval     = time.Minute
	// agyRunLimit ends a CLI run that hangs, so the next read still happens. The CLI is a local child process;
	// this is not a timeout on any of the hub's upstream connections.
	agyRunLimit    = 2 * time.Minute
	agyOutputLimit = 1 << 20
	agyMessageMax  = 300
	// agyPrimaryGroup is the bucket ID prefix of Antigravity's Gemini models. Its windows take the plain "5h" and
	// "7d" keys, so the quota chart shows them; other model groups are namespaced, such as "3p:5h".
	agyPrimaryGroup = "gemini"
)

// agyGroupNames names Antigravity's model groups for windows that only exist in stored history.
var agyGroupNames = map[string]string{agyPrimaryGroup: "Gemini", "3p": "Claude and GPT"}

// agyEnvKeys are the variables the CLI inherits from the hub. Everything else, including the keys the hub loads
// from .env, stays out of the child process.
var agyEnvKeys = []string{"PATH", "LANG", "LC_ALL", "TZ", "TMPDIR", "TEMP", "TMP", "SYSTEMROOT", "WINDIR", "APPDATA", "LOCALAPPDATA", "USERPROFILE", "HOME"}

// externalAccount is a quota-only account: the hub reads its windows but never sends it requests.
type externalAccount struct {
	AuthID   string
	Provider string
	Source   string
	Label    string
	Plan     string
	Windows  []QuotaWindow
	// Error is the last read's failure; Windows then keep the last successful read.
	Error string
}

type agyConfig struct {
	path     string
	home     string
	label    string
	plan     string
	interval time.Duration
}

// agyConfigFromEnv reads INSIGHTS_AGY_*; ok is false when INSIGHTS_AGY_PATH is not set.
func agyConfigFromEnv() (agyConfig, bool) {
	cfg := agyConfig{
		path:     strings.TrimSpace(os.Getenv("INSIGHTS_AGY_PATH")),
		home:     strings.TrimSpace(os.Getenv("INSIGHTS_AGY_HOME")),
		label:    firstNonEmpty(strings.TrimSpace(os.Getenv("INSIGHTS_AGY_LABEL")), "Antigravity"),
		plan:     strings.TrimSpace(os.Getenv("INSIGHTS_AGY_PLAN")),
		interval: defaultAgyInterval,
	}
	if cfg.path == "" {
		return agyConfig{}, false
	}
	if raw := strings.TrimSpace(os.Getenv("INSIGHTS_AGY_INTERVAL")); raw != "" {
		interval, errParse := time.ParseDuration(raw)
		if errParse != nil || interval < minAgyInterval {
			log.Warnf("insights: INSIGHTS_AGY_INTERVAL %q is not a duration of at least %s, using %s", raw, minAgyInterval, defaultAgyInterval)
		} else {
			cfg.interval = interval
		}
	}
	return cfg, true
}

// externalAccounts lists the quota-only accounts read from outside the hub's credentials.
func (s *Service) externalAccounts() []*externalAccount {
	if s == nil {
		return nil
	}
	if account := s.agy.Load(); account != nil {
		return []*externalAccount{account}
	}
	return nil
}

func (s *Service) runAgy(ctx context.Context, cfg agyConfig) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.readAgy(ctx, cfg, time.Now().UTC())
		timer.Reset(cfg.interval)
	}
}

// agyUsageRunner runs the CLI; tests replace it.
var agyUsageRunner = runAgyUsage

// readAgy runs the CLI once and publishes the result for the sampler and the pages.
func (s *Service) readAgy(ctx context.Context, cfg agyConfig, now time.Time) {
	output, errRead := agyUsageRunner(ctx, cfg)
	var windows []QuotaWindow
	if errRead == nil {
		windows, errRead = parseAgyUsage(output, now)
	}
	if errRead != nil && ctx.Err() != nil {
		return // the hub is stopping
	}
	account := &externalAccount{AuthID: agyAuthID, Provider: agyProvider, Source: agySource, Label: cfg.label, Plan: cfg.plan, Windows: windows}
	previous := s.agy.Load()
	if errRead != nil {
		account.Error = errRead.Error()
		if previous != nil {
			account.Windows = previous.Windows
		}
		if previous == nil || previous.Error != account.Error {
			log.Warnf("insights: Antigravity quota: %s", account.Error)
		}
	} else if previous != nil && previous.Error != "" {
		log.Info("insights: Antigravity quota is readable again")
	}
	s.agy.Store(account)
}

func runAgyUsage(ctx context.Context, cfg agyConfig) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, agyRunLimit)
	defer cancel()
	cmd := exec.CommandContext(runCtx, cfg.path, "usage", "--json")
	cmd.Env = agyEnv(cfg.home)
	cmd.Dir = cfg.home
	var stdout, stderr cappedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if errRun := cmd.Run(); errRun != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("agy usage did not finish within %s", agyRunLimit)
		}
		if detail := firstNonEmpty(firstLine(stderr.String()), firstLine(stdout.String())); detail != "" {
			return nil, fmt.Errorf("agy usage: %s", detail)
		}
		return nil, fmt.Errorf("agy usage: %w", errRun)
	}
	return stdout.Bytes(), nil
}

func agyEnv(home string) []string {
	env := make([]string, 0, len(agyEnvKeys)+1)
	for _, key := range agyEnvKeys {
		if home != "" && (key == "HOME" || key == "USERPROFILE") {
			continue
		}
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	if home != "" {
		env = append(env, "HOME="+home)
		if runtime.GOOS == "windows" {
			env = append(env, "USERPROFILE="+home)
		}
	}
	return env
}

type agyUsageOutput struct {
	Status   string `json:"status"`
	Response string `json:"response"`
	Error    string `json:"error"`
	Command  struct {
		Name string `json:"name"`
		Data struct {
			Groups []agyGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyGroup struct {
	Name    string      `json:"name"`
	Buckets []agyBucket `json:"buckets"`
}

type agyBucket struct {
	ID                string   `json:"id"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

// parseAgyUsage turns `agy usage --json` output into quota windows observed at now.
func parseAgyUsage(data []byte, now time.Time) ([]QuotaWindow, error) {
	var out agyUsageOutput
	if errDecode := json.Unmarshal(data, &out); errDecode != nil {
		return nil, fmt.Errorf("agy usage printed unreadable output: %w", errDecode)
	}
	if !strings.EqualFold(out.Status, "SUCCESS") {
		return nil, fmt.Errorf("agy usage: %s", firstNonEmpty(firstLine(out.Error), firstLine(out.Response), "status "+firstNonEmpty(out.Status, "missing")))
	}
	if out.Command.Name != "usage" {
		return nil, fmt.Errorf("agy usage answered for command %q", out.Command.Name)
	}
	seen := make(map[string]bool)
	var windows []QuotaWindow
	for _, group := range out.Command.Data.Groups {
		for _, bucket := range group.Buckets {
			window, ok := agyWindow(group.Name, bucket, now)
			if !ok || seen[window.Key] {
				continue
			}
			seen[window.Key] = true
			windows = append(windows, window)
		}
	}
	if len(windows) == 0 {
		return nil, errors.New("agy usage reported no quota windows")
	}
	sort.Slice(windows, func(i, j int) bool { return windowSortKey(windows[i].Key) < windowSortKey(windows[j].Key) })
	return windows, nil
}

func agyWindow(groupName string, bucket agyBucket, now time.Time) (QuotaWindow, bool) {
	if bucket.RemainingFraction == nil {
		return QuotaWindow{}, false
	}
	base, minutes := agyWindowBase(bucket.Window)
	if base == "" {
		return QuotaWindow{}, false
	}
	// Bucket IDs read "<group>-<window>", such as "gemini-5h" and "3p-weekly".
	group, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(bucket.ID)), "-")
	if group == "" {
		group, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(groupName)), " ")
	}
	key := base
	if group != agyPrimaryGroup {
		key = group + ":" + base
	}
	label := agyWindowLabel(key)
	if name := agyGroupName(groupName); name != "" {
		label = name + " " + strings.ToLower(coreauth.QuotaWindowLabel("", base))
	}
	remaining := math.Min(1, math.Max(0, *bucket.RemainingFraction))
	window := QuotaWindow{
		Key:           key,
		Label:         label,
		UsedPct:       math.Round((1-remaining)*10000) / 100,
		WindowMinutes: minutes,
		ObservedAt:    now,
	}
	if resetsAt, errParse := time.Parse(time.RFC3339, strings.TrimSpace(bucket.ResetTime)); errParse == nil {
		window.ResetsAt = resetsAt.UTC()
	}
	return window, true
}

// agyWindowBase maps the CLI's window name to the hub's window key and length.
func agyWindowBase(window string) (string, int64) {
	switch window = strings.ToLower(strings.TrimSpace(window)); window {
	case "5h":
		return "5h", 300
	case "weekly":
		return "7d", 10080
	case "daily":
		return "1d", 1440
	}
	return window, 0
}

// agyGroupName shortens a group name such as "Gemini Models" to "Gemini".
func agyGroupName(name string) string {
	name = strings.TrimSpace(name)
	const suffix = " models"
	if len(name) > len(suffix) && strings.EqualFold(name[len(name)-len(suffix):], suffix) {
		name = name[:len(name)-len(suffix)]
	}
	return name
}

// agyWindowLabel names an Antigravity window key, such as "Gemini 5-hour" for "5h" and "Claude and GPT weekly"
// for "3p:7d".
func agyWindowLabel(key string) string {
	group, base, namespaced := strings.Cut(key, ":")
	if !namespaced {
		group, base = agyPrimaryGroup, key
	}
	return firstNonEmpty(agyGroupNames[group], group) + " " + strings.ToLower(coreauth.QuotaWindowLabel("", base))
}

func firstLine(text string) string {
	text = strings.TrimSpace(text)
	if line, _, found := strings.Cut(text, "\n"); found {
		text = strings.TrimSpace(line)
	}
	if len(text) > agyMessageMax {
		text = strings.ToValidUTF8(text[:agyMessageMax], "") + "…"
	}
	return text
}

// cappedBuffer keeps the first agyOutputLimit bytes of a stream and drops the rest.
type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := agyOutputLimit - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
