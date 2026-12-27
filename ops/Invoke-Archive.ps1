#Requires -Version 7.2
# Administer the Luna archive from the operator workstation. No vault material
# is saved on the VM. The running hub receives no archive configuration.
[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [ValidateSet('init', 'stats', 'verify', 'import-t3', 'check-t3', 'recent')]
    [string] $Action,

    [IO.Stream] $InputStream
)

$ErrorActionPreference = 'Stop'
$actionName = $Action.ToLowerInvariant()
$reading = $actionName -in 'import-t3', 'check-t3'
if ($reading -and !$InputStream) {
    if (![Console]::IsInputRedirected) { throw 'Redirect JSONL to stdin or supply an input stream.' }
    $InputStream = [Console]::OpenStandardInput()
}
if ($reading -and !$InputStream.CanRead) { throw 'A readable input stream is required.' }
if (!$reading -and $InputStream) { throw 'This operation does not accept input.' }

# Keep the two key lines and the binary UTF-8 stream on a single SSH pipe.
$remote = @'
set -eu
test "$(hostname)" = luna
test "$(id -un)" = agent-remote
test "$(systemctl show cliproxyapi-hub.service -p User --value)" = luna
test "$(systemctl show cliproxyapi-hub.service -p WorkingDirectory --value)" = /opt/cliproxyapi
exec sudo -n -H -u luna bash -c '
    set -eu
    umask 077
    ulimit -c 0
    cd /opt/cliproxyapi
    IFS= read -r domain
    IFS= read -r key
    [[ $domain =~ ^[0-9a-fA-F]{64}$ && $key =~ ^[0-9a-fA-F]{64}$ ]]
    export STANDIN_ARCHIVE_DOMAIN_KEY="$domain" STANDIN_ARCHIVE_KEYS="1=$key"
    export STANDIN_ARCHIVE_DIR=/opt/cliproxyapi/data/conversation-archive
    export GOMAXPROCS=2 GOMEMLIMIT=384MiB
    exec nice -n 10 ./bin/stand-in-archive "$1"
' archive
'@
$ssh = [Diagnostics.Process]::new()
$ssh.StartInfo.FileName = (Get-Command ssh -CommandType Application | Select-Object -First 1).Source
$ssh.StartInfo.UseShellExecute = $false
$ssh.StartInfo.RedirectStandardInput = $true
$ssh.StartInfo.RedirectStandardOutput = $true
$ssh.StartInfo.StandardInputEncoding = [Text.UTF8Encoding]::new($false)
foreach ($arg in @('-T', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=10', '-o', 'StrictHostKeyChecking=yes', 'luna', ($remote.Replace([string][char]13, '') + ' ' + $actionName))) {
    $ssh.StartInfo.ArgumentList.Add($arg)
}
$started = $false
$header = $null
try {
    $domain = Get-Secret -Name CLIProxyAPI.Archive.DomainKey -Vault LocalSecrets -AsPlainText
    $key = Get-Secret -Name CLIProxyAPI.Archive.EncryptionKeyV1 -Vault LocalSecrets -AsPlainText
    if ($domain -notmatch '^[0-9a-f]{64}$' -or $key -notmatch '^[0-9a-f]{64}$' -or $domain -eq $key) {
        throw 'Invalid archive key configuration.'
    }
    $started = $ssh.Start()
    if (!$started) { throw 'Unable to start SSH.' }
    $output = $ssh.StandardOutput.ReadToEndAsync()
    $pipe = $ssh.StandardInput.BaseStream
    $header = [Text.Encoding]::ASCII.GetBytes($domain + [char]10 + $key + [char]10)
    $pipe.Write($header)
    [Array]::Clear($header)
    $domain = $key = $null
    if ($reading) { $InputStream.CopyTo($pipe) }
    $ssh.StandardInput.Close()
    $ssh.WaitForExit()
    if ($ssh.ExitCode -ne 0) { throw 'Remote archive command failed.' }
    $output.GetAwaiter().GetResult().TrimEnd()
} finally {
    $domain = $key = $null
    if ($header) { [Array]::Clear($header) }
    if ($started -and !$ssh.HasExited) {
        $ssh.StandardInput.Close()
        $ssh.WaitForExit()
    }
    $ssh.Dispose()
}
