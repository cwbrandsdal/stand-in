# Operating the stand-in hub

Open the **stand-in** T3 project on **ProArt** (`D:\GitHub\stand-in`). The fork is
[`cwbrandsdal/stand-in`](https://github.com/cwbrandsdal/stand-in) (`origin`).
Fetch upstream changes from [`router-for-me/CLIProxyAPI`](https://github.com/router-for-me/CLIProxyAPI)
(`upstream`). Keep the Go module path unchanged. Check the fork's model additions, quota routing,
Insights and Luna integration when merging upstream.

## Production

The shared hub runs on the **Luna Ubuntu VM**. ProArt and R2-D2 are clients. Neither workstation
needs to stay signed in for the hub to run. The [Windows installer](windows/README.md) is for a
separate Windows-hosted hub. Running it on ProArt would create another server.

| Item | Location |
| --- | --- |
| SSH from ProArt | `ssh luna` |
| Service | `cliproxyapi-hub.service`, running as `luna` |
| Working directory and executable | `/opt/cliproxyapi` and `bin/cli-proxy-api` |
| VM-local state | `config.yaml`, `.env`, `auths/`, `agy/`, `data/insights.db`, `backups/`, `logs/`, `static/` |
| Interfaces | TCP 8317. Claude uses the base URL, Codex uses `/v1`, the dashboard uses `/insights`. |

Luna Core reaches the hub on loopback for inference and subscription insights. The hub sends alerts
to Core on port 8787. Core and voice are separate services managed in the Luna repository.
Keep credentials, runtime files and private addresses out of this public fork. The internal
`X:\10-Operations\server\hyper-v\runbooks\create-luna.md` covers the network and VM setup.
For client setup see `X:\10-Operations\runbooks\cliproxyapi-client-proart.md`.

## Optional conversation archive

The [local archive guide](conversation-archive.md) covers the opt-in SQLite database,
encrypted content files, capacity limits, recovery and deletion. Recording is off by
default. It uses the same VM as the hub and remains separate from Insights.
The [T3 import instructions](conversation-archive.md#importing-regular-t3-code-conversations)
cover offline history import and verification without enabling live recording.
Use the [read-only reports](conversation-archive.md#reports-and-queries-from-proart)
for workload, usage, latency, cache, storage reuse and recording health.
Run `./ops/Get-ArchiveReport.ps1 -By Model -ReuseSample 100` from ProArt.
The [pack index upgrade](conversation-archive.md#upgrading-the-pack-index)
is an explicit offline operation for older stores.

## Read-only checks from ProArt

```powershell
ssh -o BatchMode=yes luna 'hostname; id -un; systemctl show cliproxyapi-hub.service -p ActiveState -p SubState -p User -p WorkingDirectory'
ssh -o BatchMode=yes luna 'curl -fsS -o /dev/null -w "%{http_code}\n" http://127.0.0.1:8317/insights'
ssh -o BatchMode=yes luna 'sudo -n -u luna /opt/cliproxyapi/bin/cli-proxy-api -h 2>&1 | head -n 1'
```

Expect host `luna`, an active, running unit and HTTP 200. The last line identifies the installed build.
The dashboard check only verifies that the page loads. Use the normal client on ProArt to check
authenticated model access. Never print keys, raw headers, the environment or credential files.

## Provider sign-in

When the owner requests a sign-in, use the VM's `hub-login` helper from a terminal on ProArt.
For Codex run `ssh -t luna hub-login codex`. For Claude run
`ssh -t -L 54545:127.0.0.1:54545 luna hub-login claude` so the local browser can reach the callback.
Leave credentials on the VM.

## Building and releasing

Build from a known revision on ProArt. Run the affected Go tests and check `git status --short` for
local changes before comparing a build with a deployed version. A commit ID alone can omit local changes.
For a Linux build, run these commands in a fresh PowerShell 7 session at the repository root.

```powershell
$env:GOTOOLCHAIN = 'go1.27.3'
$env:GOOS = 'linux'
$env:GOARCH = 'amd64'
$env:CGO_ENABLED = '0'
$revision = git rev-parse --short=12 HEAD
if ($LASTEXITCODE -ne 0 -or (git status --porcelain)) { throw 'Build a clean, committed revision' }
$stamp = [datetime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ')
$out = Join-Path $env:TEMP "cli-proxy-api-$revision"
go build -trimpath -ldflags "-s -w -X main.Version=stand-in -X main.Commit=$revision -X main.BuildDate=$stamp" -o $out ./cmd/server
if ($LASTEXITCODE -ne 0) { throw 'Linux build failed' }
Get-FileHash -LiteralPath $out -Algorithm SHA256
```

A build does not deploy. Only deploy or restart when explicitly requested.

1. Verify the host, operator and unit. Arrange an idle window because a restart interrupts live streams,
   including T3 sessions using the hub.
2. Stage and verify the SHA-256 on Luna. Back up the existing binary and configuration with their
   permissions intact. Keep the backup on the VM.
3. Install only the binary as `luna:luna` mode `0755` with an atomic rename on the same filesystem.
   Preserve the VM's configuration, credentials and database. Restart only `cliproxyapi-hub.service`.
4. Recheck the unit, installed version and dashboard. Verify the required models through the client.
   If verification fails, restore the saved binary, restore any configuration changed during the update,
   restart the same unit and repeat the checks.
