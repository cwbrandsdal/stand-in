# Legacy Windows hub operations

**The shared hub runs on the Luna VM.** Use [Luna hub operations](../README.md) from ProArt.
This guide describes a separate Windows installation. Its installer, firewall rules, client provisioning,
key rotation and scheduled task commands only affect that Windows host.

Scripts that run this fork as the always-on CLIProxyAPI hub for Claude Code, Codex and T3 Code
on a Windows machine, with every other machine on the LAN pointing at it.

| Script | Purpose | Elevation |
| --- | --- | --- |
| `Install-Hub.ps1` | Build, create missing keys in SecretStore, write `config.yaml`/`.env` once, register and start the logon task. Rerun after code changes to update. | No |
| `Start-Hub.ps1` | Supervisor run by the `CLIProxyAPI Hub` task; restarts the server when it exits. | No |
| `Add-HubFirewallRule.ps1` | Allow the listed LAN hosts on TCP 8317 and remove Windows' auto-created block rules for the binary. | Yes |
| `Add-HubClient.ps1` | Add a client machine: create its key in SecretStore, add it to `config.yaml` (hot-reloaded), name its IP on the dashboard and add the IP to the firewall rule. | Asks for the firewall step |
| `Connect-HubToLuna.ps1` | Create the hub's alert source in Luna, store its token in SecretStore, point the hub at it and restart the hub. | No |

## Layout

Runtime state lives outside the repository, in `D:\Knowledge\00-Control\services\cliproxyapi`:

| Path | Contents |
| --- | --- |
| `bin\cli-proxy-api.exe` | Installed build (the repository build output is never run directly). |
| `config.yaml` | Hub configuration. Created once; edit in place. The management key is stored as a bcrypt hash. |
| `.env` | Non-secret settings, such as `INSIGHTS_HOST_LABELS`, `INSIGHTS_RETENTION_DAYS` and `INSIGHTS_BACKUP_DIR`, plus `INSIGHTS_VIEWER_KEY_SHA256` (the hash of the viewer key, kept in sync by `Install-Hub.ps1`). |
| `auths\` | OAuth credential files, one per signed-in account. Never copy or commit these. |
| `data\insights.db` | SQLite usage and quota history (see below). |
| `logs\` | Server logs plus `supervisor.log`. |
| `static\management.html` | Upstream management panel, downloaded on first use. |

Secrets live in Windows SecretStore (vault `LocalSecrets`), never in the repository:

| Secret | Used by |
| --- | --- |
| `CLIProxyAPI.Hub.ManagementKey` | Management panel, `/insights`, T3 Code's hub connection. Full control, including downloading OAuth credentials. |
| `CLIProxyAPI.Hub.InsightsViewerKey` | `/insights` only: the read-only key for phones and remote access, and for Luna Core, which reads `/insights/overview` and `/insights/waste` with it. It cannot open any other management route. |
| `CLIProxyAPI.Hub.ClientKey.<machine>` | One client key per machine (`cpa-<machine>-<random>`); the dashboard attributes usage by `<machine>`. |
| `Luna.Alerts.Hub.Token` | Optional. The hub's alert source token in Luna (`Connect-HubToLuna.ps1`); `Start-Hub.ps1` passes it to the hub process as `INSIGHTS_LUNA_TOKEN`. Luna keeps only its hash. |

Use each machine's entry in the password manager when configuring a client. Keep key values out of terminal output.

## First-time setup

1. Install and start: `pwsh -File ops\windows\Install-Hub.ps1 -HostLabels @{ '192.168.1.170' = 'ProArt'; '192.168.1.171' = 'Deathstar' }`
2. From an elevated PowerShell: `pwsh -File ops\windows\Add-HubFirewallRule.ps1 -RemoteAddress 192.168.1.170,192.168.1.171`
   If Windows shows an "allow access" prompt for `cli-proxy-api.exe`, cancel it; the script handles access.
3. Sign accounts in on the hub. The browser flow completes on this machine:

   ```powershell
   cd D:\Knowledge\00-Control\services\cliproxyapi
   .\bin\cli-proxy-api.exe -config .\config.yaml -claude-login
   .\bin\cli-proxy-api.exe -config .\config.yaml -codex-login      # or -codex-device-login
   ```

   Repeat per account. The running hub picks up new credential files without a restart. You can also use
   **OAuth Login** in `http://127.0.0.1:8317/management.html`.
4. For each Codex credential, enable the upstream websocket transport (otherwise Codex's websocket requests fall
   back to HTTP). Either set `"websockets": true` in its JSON file under `auths\`, or call
   `PATCH /v8/management/credentials/fields` with `{"name": "<file name>", "websockets": true}`. To bench an
   account, set `"disabled": true` the same way.

Check from another machine with its configured client. An authenticated request to `/v1/models`
returns a JSON model list once accounts are signed in.

## Pointing clients at the hub (manual; review first)

Use `http://127.0.0.1:8317` on the hub itself. Replace `<hub>` below with the server's LAN address.
For the shared hub use the Luna address in the internal client runbook. Back up each file before editing.
Replace `<machine>` with `r2-d2`, `proart` or `deathstar`.

To add a machine later, run `Add-HubClient.ps1 -Name <machine> -Label '<Name>' -Address <ip> -CopyKey`.
The Mac mini (`mac-mini`) keeps its key in the macOS login Keychain instead of SecretStore and reads it with
`/usr/bin/security find-generic-password -s CLIProxyAPI.Hub.ClientKey.mac-mini -w`; see
`X:\10-Operations\runbooks\cliproxyapi-client-mac-mini.md`.

Both clients read the machine's client key from SecretStore with a command, so the key never sits in a config
file. On ProArt and Deathstar, store that machine's key locally first (copy it from the password manager when
prompted): `X:\60-Secrets\scripts\Set-RepoSecret.ps1 CLIProxyAPI.Hub.ClientKey.<machine> -SkipAzureKeyVault`.

Claude Code: `settings.json` in the Claude config directory (`CLAUDE_CONFIG_DIR`, or `~/.claude`). The helper
command has no inner quotes on purpose, so it works whether Claude Code runs it through cmd.exe or Git Bash:

```json
{
  "apiKeyHelper": "pwsh -NoProfile -NonInteractive -Command Get-Secret -Name CLIProxyAPI.Hub.ClientKey.<machine> -AsPlainText",
  "env": {
    "ANTHROPIC_BASE_URL": "http://<hub>:8317"
  }
}
```

If that config directory holds a claude.ai login, run `/logout` there first, because the login conflicts with
the helper. To undo, remove both keys and run `/login`. To try the hub without touching the normal setup, use a
second directory, such as `$env:CLAUDE_CONFIG_DIR = "$HOME\.claude-hub"; claude`.

Codex (0.165 or later): `config.toml` in `CODEX_HOME` (or `~/.codex`). The `auth` table runs the command and
sends its output as the bearer token. Put the `model_provider` line among the top-level settings before the
first `[table]`, and the two tables at the end of the file. In TOML, every line after a table header belongs to
that table, so a top-level setting such as `notify` placed below `[model_providers.cliproxy.auth]` is silently
moved into it (Codex warns `model_providers.cliproxy.auth.notify is ignored`).

```toml
model_provider = "cliproxy"

[model_providers.cliproxy]
name = "CLIProxyAPI hub"
base_url = "http://<hub>:8317/v1"
wire_api = "responses"
requires_openai_auth = false
supports_websockets = true

[model_providers.cliproxy.auth]
command = "pwsh"
args = ["-NoProfile", "-NonInteractive", "-Command", "Get-Secret -Name CLIProxyAPI.Hub.ClientKey.<machine> -AsPlainText"]
```

To undo, remove the `model_provider` line. The ChatGPT login in `auth.json` is still there.

Both snippets were tested against the hub on 2026-10-29 (Claude Code through `apiKeyHelper`; Codex through the
command-based auth over upstream websockets).

T3 Code runs providers with the environment machine's CLI configuration. Claude follows the Claude Code
settings above. For Codex, choose **Use existing CLI**; **Continue with ChatGPT** bypasses the hub. For pooled
limits, use **Settings → Providers → Usage providers → Add hub** with `http://<hub>:8317` and the
management key.

The hub treats T3 Code (`native-entrypoints: ["t3-code"]` under `upstream.claude.header-defaults`) as native
Claude Code, so T3 Code's own Claude Code version reaches Anthropic. Without it, the hub rewrites the request to
the built-in Claude Code 2.1.280 profile, and Anthropic rejects models that need a newer client (Fable 5.2 needs
2.1.290 or newer). On a hub installed before 9 November 2026, add that block to `config.yaml` by hand; the hub
reloads it automatically.

House rules from the T3 Code guide: use the Claude subscriptions only through Claude Code, and never serve
other people's traffic through the hub.

## Routing

`routing.strategy: "reset-aware"` sends each new thread to the account whose weekly quota resets soonest, so
quota that would otherwise expire unused at a weekly reset is spent first. Weekly windows recur on a fixed
schedule per account, while 5-hour windows only limit the pace, so the weekly reset decides the order. An
account with under 2% left in any window moves to the back; one that hits a limit cools down until the reset
Anthropic reports, and the request moves on to the next account without an error reaching the client. Quota
readings are kept in memory, so after a restart (or for a newly added account) an account that has not answered
yet gets the next new thread first; its first answer then places it by its reset. A credential `priority` in an
auth file still comes first ("Use first" on the dashboard sets it), so leave it unset to let the resets decide.

Session affinity (`session-affinity-ttl: "1h"`) keeps a working thread on its account so its prompt cache stays
valid; only new threads and threads idle for an hour follow the order. The dashboard's Routing card switches
between soonest reset first, round robin and fill first. Changes go through the management API, so they work
only at the hub's own address with the management key; `insights.brandsdal.io` forwards reads only.

## Prompt cache

Claude keeps a cached prompt for 5 minutes by default, or 1 hour when the request asks for it, and every cache
hit restarts the timer. Writing to the 1-hour cache costs more per token than writing to the 5-minute one
(2× and 1.25× the input price on the API), reading costs a fraction of either, and a thread that pauses longer
than its cache lifetime writes the whole conversation again on its next turn. Claude Code requests the 1-hour
lifetime for its main conversation only when it is signed in to a Claude subscription itself
([How Claude Code uses prompt caching](https://code.claude.com/docs/en/prompt-caching)). Pointed at the hub
with a client key it counts as an API-key login and requests 5 minutes, unless its settings set
`"promptCacheTtl": "1h"` (or `CLAUDE_CODE_PROMPT_CACHE_TTL=1h`; Claude Code 2.1.242 or later). Subagents,
compaction and titles use 5 minutes unless `subagentPromptCacheTtl` is set. The hub forwards a confirmed Claude
Code request's cache settings unchanged; it raises bare cache markers to 1 hour only on requests it rewrites as
Claude Code for other clients. The cache is per account, so a thread that moves account writes it again.

On OpenAI's API, organizations without Zero Data Retention get extended caching by default (typically about 30
minutes, up to 24 hours), and GPT-5.6 and later keep a cached prompt at least 30 minutes, or 12 hours on request
([prompt caching](https://developers.openai.com/api/docs/guides/prompt-caching)). Codex on a ChatGPT plan gets
whatever OpenAI's backend applies, and its responses report no lifetime. The Prompt cache section records
lifetimes from 9 November 2026 on.

## Insights dashboard and database

`http://<hub>:8317/insights` (from the office LAN and the IKEv2 VPN also `https://insights.brandsdal.io`,
through Caddy on Coruscant, which forwards only the dashboard routes; see
`X:\10-Operations\server\caddy\runbooks\insights-https-lan-vpn-access.md`) has these sections, top to bottom:

- **Alerts**: open alerts, most severe first (see [Alerts and Luna](#alerts-and-luna)).
- **Quota and routing**: the routing strategy (see [Routing](#routing)), then one card per provider. Each card
  says where new threads go and why, and charts every account's own window as its own line (0–100%, recorded,
  then projected at the current burn following the routing), with each reset marked. Plans differ in size, so
  the dashboard never adds accounts' percentages together. The stats show how many accounts can take work, the
  next reset, how much quota would expire unused at each account's reset at the current pace, and the first
  account to run out. Account rows come in routing order with their own windows only: an account without a
  5-hour window shows "No 5-hour limit" and no bar. A window an account stopped reporting is dropped once its
  period has ended and the account's other windows have kept arriving for 6 hours. Anthropic removed the 5-hour
  window for verified Claude Ultra accounts from 30 October 2026 (Pro and Max keep it; see
  [usage limits](https://support.claude.com/en/articles/11647753-how-do-usage-and-length-limits-work)). The
  5-hour chart option appears only while some account still reports one. With the management key, at the hub's
  own address, an account row can be paused or set to be used first.
- **Usage**: tokens, requests, API value, cache hit rate and latency, by model, account, machine and tool, plus a
  weekday/hour heatmap.
- **Prompt cache**: the share of input served from cache, how much of each machine and tool's cache writes were
  kept 1 hour or 5 minutes, and how long a thread stays on its account (see [Prompt cache](#prompt-cache)).
- **Accounts**: each account's share of its provider's traffic, API value, monthly pace against the plan price,
  the window closest to its limit, a tokens-per-account chart per provider, and sessions that moved between
  accounts (failover after an error, or affinity expiry after an idle gap).
- **Waste**: threads whose first request wrote a very large prompt cache (Claude through the Codex harness),
  cache written again after an idle gap, fast-mode refusals per machine and tool, and account moves.
- **Threads**: agent threads (client sessions) by API value or recency, with harness, models and first cache
  write. Select one for its cumulative cost and every request.
- **Errors and latency**: failures by cause over time and by machine and tool, latency and time-to-first-token
  percentiles (p50/p90/p99) per model, and rejected client or management keys.
- **Session affinity** and **Recent requests**.
- **Data and settings**: alert settings, backups, price table, and the SQL console (management key only).

**API value** prices each request at the provider's public API list price (standard, priority/fast, ultrafast
and flex tiers, long-context rates, Anthropic's fast-mode multiplier). Subscriptions are not billed per token;
the figure shows what the same traffic would cost on the API, and the Accounts table compares each account's
monthly pace with its plan price. Codex plans are priced from the plan name (Plus $20, Pro $200, Pro Lite $100,
Pro Max $500); Claude credentials do not report a plan, so enter the price in the Plan price column (management
key). Prices start from a built-in table and refresh daily from LiteLLM's public price list
(`INSIGHTS_PRICES_URL`, or `off`); rows recorded before their model had a price are priced on the next refresh.

The dashboard asks for an access key and keeps it in the browser's local storage. Two keys work:

- The **viewer key** (`CLIProxyAPI.Hub.InsightsViewerKey`) opens only the insights endpoints
  (`/v8/management/insights/*`). Use it on phones and other read-only clients. The page then shows
  "read-only key" and hides the Management link.
- The **management key** also works, but it controls the whole hub, so keep it to trusted computers. Only it
  can change alert settings and plan prices, run a backup, send a test alert to Luna or use the SQL console; the hub
  answers 403 to the viewer key for those.

To copy a key on a Windows hub without displaying it:
`Get-Secret -Name CLIProxyAPI.Hub.InsightsViewerKey -Vault LocalSecrets -AsPlainText | Set-Clipboard`.
To rotate the viewer key, remove that secret (`Remove-Secret -Name CLIProxyAPI.Hub.InsightsViewerKey -Vault LocalSecrets`)
and run `Install-Hub.ps1`, which creates a new one, updates the hash in `.env` and restarts the hub.

The page fits phone screens; tap a chart to see its values. It is dark by default; **Dark**, **Light** and
**Auto** (follow the device) at the top switch it, and the choice is kept in the browser.
After 5 wrong keys the hub blocks that IP address from all management endpoints for 30 minutes, even for the
right key, and the viewer key counts toward the same limit. The dashboard then shows "IP banned due to too many failed attempts". Wait it out, or restart the hub
to clear it, since the ban is kept in memory only.

Recording is passive. Request rows come from the proxy's usage pipeline. Quota points come from the rate-limit
signals already present on upstream responses, so the hub makes no extra calls to Anthropic or OpenAI.
Prompts and responses are never stored. Client keys are stored only as a 4-byte fingerprint and the
`<machine>` label.

`data\insights.db` is SQLite in WAL mode, safe to read while the hub runs. Timestamps are Unix milliseconds (UTC).
The hub upgrades older databases on start (`PRAGMA user_version` 3): it adds the new columns and classifies
earlier failures from their status code. A Claude 429 that the same session retried successfully within 15
seconds is taken to be a fast-mode refusal. Version 3 adds `cache_write_1h_tokens` and records in `meta`
(`cache_ttl_since_ms`) when it started, since older rows did not split cache writes by lifetime.

| Table | Rows |
| --- | --- |
| `requests` | One per upstream request: provider, model, account, machine IP, tool, client-key label, session, status, latency, TTFT, token buckets (uncached input, cache read, cache write, output, reasoning), `cache_write_1h_tokens` (the part of the cache write kept an hour or longer), `error_class` (why a failed request failed: `fast_mode`, `rate_limit`, `overloaded`, `upstream_auth`, `context_length`, `model_not_found`, `bad_request`, `client_cancelled`, `stream_truncated`, `upstream_error`, `other`) and `cost_usd` (API value; NULL for unknown models). |
| `quota_samples` | Quota window observations per account: `window_key` (`5h`, `7d`, `7d_oi` = Fable weekly, …), `used_pct`, `resets_at_ms`. |
| `accounts` | Latest label, email and plan per credential, and `monthly_usd` (the plan price set on the dashboard). |
| `alerts` | Raised alerts: kind, severity, title and text, Luna fingerprint, delivery to Luna (`push_status`), when it was marked seen, and when and how it resolved. |
| `access_failures` | Rejected client and management keys: kind, status, source address and route. The key itself is never stored. |
| `meta` | Alert settings and the last backup and alert check. |

```sql
-- Tokens and cache hit rate per day and account (local time)
SELECT date(ts_ms / 1000, 'unixepoch', 'localtime') AS day, account,
       SUM(total_tokens) AS tokens,
       ROUND(100.0 * SUM(cache_read_tokens) / NULLIF(SUM(input_tokens + cache_read_tokens + cache_write_tokens), 0), 1) AS cache_hit_pct
FROM requests GROUP BY day, account ORDER BY day DESC;
```

The **SQL console** on the dashboard (management key) runs one `SELECT`, `WITH` or `VALUES` statement at a
time on a separate read-only connection (`mode=ro`, `query_only`), returns at most 1,000 rows and stops after
20 seconds. Its Examples menu has queries for cost per machine, daily cost, the most expensive threads, failures,
cache hit rate, quota history and alerts.

### Alerts and Luna

Every minute the hub checks:

| Alert | Raised when | Severity | To Luna |
| --- | --- | --- | --- |
| Limit at N% | An account passes the threshold (default 80%) of a window; once per window period and threshold. | warning | Limits |
| Limit reached | A window reaches 100%. | critical | Limits |
| On pace to run out | A window that is at least 50% used would reach 100% before it resets, at the burn rate of the last hour (5-hour windows) or six hours (weekly windows). | warning | Limits |
| Sign-in failing | Requests to an account fail with an authentication error (repeats every 6 hours while it lasts). | critical | Limits |
| Fast mode refused | One machine and tool collect 5 fast-mode refusals in a clock hour. | warning | Waste |
| Large first cache write | A new thread's first request writes more than `INSIGHTS_WASTE_FIRST_WRITE` tokens (100K). | info or warning | no |
| Sessions moved between accounts | Sessions moved to another account of the same provider (one alert per provider and hour). | info | no |

Alerts always appear on the dashboard; **Seen** and **Mark all seen** close them. An alert also resolves by
itself: a limit alert when its window resets, a sign-in alert when the account serves a request again, and a
fast-mode alert after an hour without refusals.

[Luna](https://github.com/cwbrandsdal/luna) delivers them. The hub posts each alert to Luna's alert webhook as a
generic source, with one fingerprint per condition: on pace, 80% and 100% of one window period are one Luna alert
that escalates, and the hub sends "resolved" when the window resets. Luna speaks critical alerts at the next
pause in a call, or pushes them to the iPhone when no call is live; it batches warnings for five minutes and
keeps open ones in the drive brief. Quiet hours, mutes ("mute the hub for an hour") and Ack on Luna's Work screen
apply. Large first cache writes and account moves are not sent: Luna's brief reads them from the waste report.
If Luna is unreachable, the hub retries every minute for 24 hours. Which groups go to Luna (both by default) is
on the dashboard under **Data and settings**, with **Send test alert to Luna**.

For the old setup with Core and the hub on the same Windows host, the connection command was

```powershell
pwsh -File D:\Github\stand-in\ops\windows\Connect-HubToLuna.ps1
```

It runs Luna's `alert-source add 'CLIProxyAPI hub' --kind generic`, stores the token as `Luna.Alerts.Hub.Token` in
SecretStore without displaying it, writes `INSIGHTS_LUNA_ALERTS_URL=http://127.0.0.1:8787/v1/alerts/<sourceId>` to
`.env` and restarts the hub. `-Rotate` creates a new source and revokes the old one; `-Remove` revokes it and
disconnects. Set `INSIGHTS_DASHBOARD_URL` in `.env` to attach a dashboard link to each alert.

Luna reads the other direction too: its **AI subscriptions** screen and voice tool use
`GET /v8/management/insights/overview` with the viewer key. The overview lists each account's windows (used share,
reset and, when the recent burn rate gets there first, when it runs out), each provider's API value over 7 days
and monthly pace against its plan price, today's totals and three costliest threads, today's waste and the
number of open alerts.

### Antigravity quota (Gemini)

The hub does not route Antigravity traffic. Antigravity's terms forbid using its sign-in in other software (§6(a)),
and Google AI Pro and Ultra moved from Gemini CLI to Antigravity on 2026-06-18. The hub can still show this quota
by running the official Antigravity CLI. With `INSIGHTS_AGY_PATH` set, it runs `agy usage --json` (CLI v1.5.22 or
later) every five minutes and records each model group's 5-hour and weekly windows as one quota-only account. That
account gets burn rates, run-out projections and alerts like any other. The Gemini group uses the plain `5h` and
`7d` keys; other groups are namespaced, such as `3p:7d` for Claude and GPT models. The quota is shared, so the
numbers include everything that uses that Google account: the IDE and the CLI on any machine.

The terms allow running the unmodified CLI headless, and `agy usage` spends no quota. The CLI keeps its own sign-in.
The hub never reads that token, passes the CLI no secrets from `.env`, and never sends a prompt through it.

Set it up once on the hub's host, as the service user:

1. Install the CLI into a home of its own inside the runtime directory, for example
   `HOME=/opt/cliproxyapi/agy bash install.sh` (the installer is `https://antigravity.google/cli/install.sh`;
   read it first).
2. Sign in by running `agy` with that `HOME` in a terminal. Over SSH it prints a Google sign-in URL and asks for
   the code. Choose **Google OAuth**, leave the data-sharing box unticked, and answer **No, exit** to the folder
   trust question. Without a desktop keyring, the token is saved to
   `$HOME/.gemini/antigravity-cli/antigravity-oauth-token`, readable by that user only.
3. Set `INSIGHTS_AGY_PATH` and `INSIGHTS_AGY_HOME` in `.env` and restart the hub.

If the sign-in lapses, the dashboard marks the account **Quota not readable** and gives the CLI's message. Repeat
step 2 to sign in again.

### Backups

With `INSIGHTS_BACKUP_DIR` set (`Install-Hub.ps1` adds `D:\Knowledge\70-Backups\cliproxyapi`), the hub writes a
consistent copy of the database with `VACUUM INTO` once a day after 03:00 local time, as
`insights-YYYYMMDD.db`, and keeps the newest 14. The first copy is written a few minutes after the hub starts.
**Back up now** on the dashboard writes another copy. The copies are on the same disk as the hub, so they protect
against mistakes, not disk loss. To restore: stop the hub, replace `data\insights.db` with a copy (and delete
`insights.db-wal` and `insights.db-shm`), then start the hub.

### Environment settings

In `.env` in the runtime directory:

| Variable | Default | Meaning |
| --- | --- | --- |
| `INSIGHTS_HOST_LABELS` | | Machine names for client IPs: `ip=name,…`. |
| `INSIGHTS_RETENTION_DAYS` | keep everything | Delete rows (requests, quota samples, alerts, rejected keys) older than this. |
| `INSIGHTS_BACKUP_DIR` | off | Directory for nightly copies. |
| `INSIGHTS_BACKUP_HOUR`, `INSIGHTS_BACKUP_KEEP` | `3`, `14` | Local hour after which the daily copy runs; copies kept. |
| `INSIGHTS_PRICES_URL` | LiteLLM's price list | Price source refreshed daily (URL or file), or `off` for the built-in table. |
| `INSIGHTS_WASTE_FIRST_WRITE` | `100000` | First-request cache write that counts as large. |
| `INSIGHTS_WASTE_IDLE_MINUTES`, `INSIGHTS_WASTE_REWRITE_TOKENS` | `5`, `20000` | Idle gap and cache write that count as a cache rewrite. |
| `INSIGHTS_LUNA_ALERTS_URL` | | Luna's alert webhook for the hub's source (written by `Connect-HubToLuna.ps1`). |
| `INSIGHTS_DASHBOARD_URL` | | Dashboard link attached to alerts sent to Luna. |
| `INSIGHTS_AGY_PATH` | off | Antigravity CLI binary to read quota from (see above). |
| `INSIGHTS_AGY_HOME` | the hub's `HOME` | `HOME` for the CLI, where its sign-in lives. |
| `INSIGHTS_AGY_INTERVAL` | `5m` | How often to read it (at least `1m`). |
| `INSIGHTS_AGY_LABEL`, `INSIGHTS_AGY_PLAN` | `Antigravity`, none | Account name and plan shown for it. |
| `INSIGHTS_DB_PATH` | `data\insights.db` | Database location. |
| `INSIGHTS_DISABLED` | | `1` turns recording off. |

`INSIGHTS_LUNA_TOKEN` comes from SecretStore through `Start-Hub.ps1`; do not put it in `.env`.

## Updating and troubleshooting

- Update after pulling or changing code: `pwsh -File ops\windows\Install-Hub.ps1`. It rebuilds, swaps the binary and restarts.
- Restart: `Stop-ScheduledTask 'CLIProxyAPI Hub'; Start-ScheduledTask 'CLIProxyAPI Hub'`. The supervisor stops any leftover server first.
- Stop completely: `Stop-ScheduledTask 'CLIProxyAPI Hub'; Get-Process cli-proxy-api | Stop-Process`. Stopping only the task leaves the server running.
- The Windows task starts at logon. The production systemd service on Luna runs independently of user sign-in.
- Codex `token_invalidated` (401): sign that account in again with `-codex-login`.
- With a single account per provider, a limit hit has nowhere to fail over.
