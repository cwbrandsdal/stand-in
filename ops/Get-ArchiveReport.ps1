#Requires -Version 7.2
# Run the standard-library reader over SSH without installing a service or loading archive keys.
[CmdletBinding()]
param(
    [ValidateSet('Model', 'Provider', 'Hour', 'Day', 'Transport', 'Outcome', 'SessionSize', 'InputSize', 'All')]
    [string] $By = 'Model',

    [ValidateRange(1, 31)]
    [int] $Days = 1,

    [DateTimeOffset] $From,
    [DateTimeOffset] $Until = [DateTimeOffset]::UtcNow,
    [switch] $History,
    [switch] $ArchiveOnly,
    [ValidateRange(0, [long]::MaxValue)]
    [long] $AfterBlock,
    [ValidateRange(1, 500)]
    [int] $ReuseSample,
    [switch] $Json,
    [switch] $Html
)

$ErrorActionPreference = 'Stop'
if ($PSBoundParameters.ContainsKey('From') -and $PSBoundParameters.ContainsKey('Days')) {
    throw 'Use either -From or -Days.'
}
if ($History -and $PSBoundParameters.ContainsKey('By')) { throw 'History is grouped by thread creation month.' }
if ($History -and $ReuseSample) { throw 'Input reuse requires live turns.' }
if ($Json -and $Html) { throw 'Choose one report format.' }
if (!$PSBoundParameters.ContainsKey('From')) {
    $From = if ($History -and !$PSBoundParameters.ContainsKey('Days')) {
        [DateTimeOffset]::UnixEpoch
    } else { $Until.AddDays(-$Days) }
}
if ($From -lt [DateTimeOffset]::UnixEpoch -or $From -ge $Until -or (!$History -and ($Until-$From).TotalDays -gt 31)) {
    throw 'Choose a valid date range of up to 31 days for live reports.'
}

$startUs = $From.ToUnixTimeMilliseconds() * 1000
$endUs = $Until.ToUnixTimeMilliseconds() * 1000
$options = "--by $($By.ToLowerInvariant()) --start $startUs --end $endUs"
if ($History) { $options += ' --history' }
if ($ArchiveOnly) { $options += ' --archive-only' }
if ($PSBoundParameters.ContainsKey('AfterBlock')) { $options += " --after-block $AfterBlock" }
if ($ReuseSample) { $options += " --sample $ReuseSample" }
$remote = @'
set -eu
test "$(hostname)" = luna
test "$(id -un)" = agent-remote
test "$(systemctl show cliproxyapi-hub.service -p User --value)" = luna
test "$(systemctl show cliproxyapi-hub.service -p WorkingDirectory --value)" = /opt/cliproxyapi
umask 077
ulimit -c 0
cd /
exec sudo -n -H -u luna nice -n 15 ionice -c 3 python3 -I -
'@
$source = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'archive_report.py') -Encoding utf8 -Raw
$command = $remote.Replace([string][char]13, '') + ' ' + $options
$raw = $source | ssh -T -o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=10 luna $command
if ($LASTEXITCODE -ne 0 -or !$raw) { throw 'Unable to read the archive report on Luna.' }
if ($Html) {
    $template = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'archive-report.html') -Encoding utf8 -Raw
    $template.Replace('<!--REPORT-->', ($raw -join '').Replace('<', '\u003c'))
} elseif ($Json) { $raw } else { $raw | ConvertFrom-Json -Depth 8 }
