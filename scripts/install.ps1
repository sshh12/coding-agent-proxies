<#
.SYNOPSIS
  Build everything in this repo and install it into <repo>\bin (on your user PATH).

.DESCRIPTION
  - Builds apx and its claude-auto and codex-auto aliases from the same Go program.
  - Builds AIUsageWidget from widget\.
  - Nothing is stopped or replaced until all of it has compiled.
  - Works while sessions are open: running .exe files are renamed aside and cleaned up on the
    next install. The local proxy restarts, so open sessions pause for a few seconds.
  - Finds the Claude and Codex logins in your home folder and adds new ones as accounts.
  - Adds <repo>\bin to the user PATH and restricts secrets\ to the current user.
  - Imports secrets\keys.env into secrets\keys.json if present.
  - Pass -RoutingPolicy FILE to install a reviewed Starlark policy during an upgrade.
#>
[CmdletBinding()]
param([switch]$NoRestart, [switch]$NoWidget, [string]$RoutingPolicy)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$bin = Join-Path $root 'bin'
$go = (Get-Command go -ErrorAction SilentlyContinue).Source
if (-not $go) { $go = Join-Path $env:LOCALAPPDATA 'Programs\Go\bin\go.exe' }
if (-not (Test-Path $go)) { throw "Go not found. Install Go 1.27+ first." }

if ($RoutingPolicy) {
    if ($NoRestart) { throw "-RoutingPolicy requires a restart. Omit -NoRestart." }
    if ($env:CAP_URL) { throw "Unset CAP_URL to install a local routing policy." }
    $RoutingPolicy = (Resolve-Path -LiteralPath $RoutingPolicy).Path
}
$configRoot = if ($env:CAP_HOME) { $env:CAP_HOME } else { $root }
$configFile = Join-Path $configRoot 'secrets\keys.json'
if (Test-Path -LiteralPath $configFile -PathType Leaf) {
    $schema = (Get-Content -LiteralPath $configFile -Raw -Encoding UTF8 | ConvertFrom-Json).version
    if ($schema -eq 3 -and -not $RoutingPolicy) {
        throw "Export your existing policy with apx routing show. Port it to Starlark and rerun with -RoutingPolicy FILE. To explicitly use the starter policy, pass -RoutingPolicy internal\routing\default.star."
    }
    if ($schema -notin 3, 4) { throw "Unsupported keys.json version $schema. Upgrade to version 3 first." }
}

Push-Location $root
try {
    # PowerShell 5.1 turns native stderr into errors under 'Stop'; git may legitimately fail here.
    $ErrorActionPreference = 'SilentlyContinue'
    $rev = (& git rev-parse --short=12 HEAD 2>$null)
    if ($LASTEXITCODE -ne 0 -or -not $rev) { $rev = 'nogit' }
    $dirty = (& git status --porcelain 2>$null)
    if ($dirty) { $rev = "$rev-dirty" }
    $ErrorActionPreference = 'Stop'
    $version = "$rev+" + (Get-Date -Format 'yyyyMMddHHmmss')

    New-Item -ItemType Directory -Force $bin | Out-Null
    $tmp = Join-Path $bin 'apx.new.exe'
    Write-Host "building $version"
    & $go build -trimpath -ldflags "-s -w -X github.com/sshh12/coding-agent-proxies/internal/buildinfo.Version=$version" -o $tmp ./cmd/apx
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }

    if ($RoutingPolicy) {
        & $tmp routing check $RoutingPolicy | Out-Host
        if ($LASTEXITCODE -ne 0) { throw "Check the Starlark policy before installing." }
    }

    $widget = Join-Path $bin 'AIUsageWidget.exe'
    $widgetNew = Join-Path $bin 'widget.new'
    if (-not $NoWidget) { & (Join-Path $root 'widget\build.ps1') -Out $widgetNew | Out-Null }

    # Keep older scripts and running launchers on the same build when upgrading.
    $apx = Join-Path $bin 'apx.exe'
    $previous = Join-Path $bin 'cap.exe'
    $programs = @('apx.exe', 'claude-auto.exe', 'codex-auto.exe')
    if (Test-Path -LiteralPath $previous -PathType Leaf) { $programs += 'cap.exe' }
    if (-not $NoRestart) {
        $old = if (Test-Path -LiteralPath $apx) { $apx } elseif (Test-Path -LiteralPath $previous) { $previous }
        if ($old) {
            & $old stop | Out-Host
            if ($LASTEXITCODE -ne 0) { throw "Could not stop the previous proxy." }
        }
        if ($RoutingPolicy) {
            & $tmp routing apply $RoutingPolicy | Out-Host
            if ($LASTEXITCODE -ne 0) {
                if ($old) { & $old start | Out-Host }
                throw "Could not apply the routing policy."
            }
        }
    }

    # Clean up binaries left aside by earlier installs (skips ones still running).
    Get-ChildItem $bin -Filter '*.old-*' -ErrorAction SilentlyContinue | ForEach-Object {
        try { Remove-Item $_.FullName -Force -ErrorAction Stop } catch {}
    }
    $stamp = Get-Date -Format 'yyyyMMddHHmmss'
    foreach ($name in $programs) {
        $dest = Join-Path $bin $name
        if (Test-Path $dest) {
            try { Remove-Item $dest -Force -ErrorAction Stop }
            catch { Rename-Item $dest "$name.old-$stamp" }  # in use: Windows allows renaming a running exe
        }
        Copy-Item $tmp $dest
    }
    Remove-Item $tmp -Force

    # PATH (user scope) - new terminals pick it up.
    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    if (-not (($userPath -split ';') -contains $bin)) {
        [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ';' + $bin), 'User')
        Write-Host "added $bin to your user PATH (open a new terminal)"
    }

    # Secrets: owner-only ACL.
    $secrets = Join-Path $root 'secrets'
    New-Item -ItemType Directory -Force $secrets | Out-Null
    & icacls $secrets /inheritance:r /grant:r "$($env:USERNAME):(OI)(CI)F" /grant:r "SYSTEM:(OI)(CI)F" | Out-Null

    $envFile = Join-Path $secrets 'keys.env'
    if (Test-Path $envFile) {
        & $apx keys import $envFile | Out-Host
        Write-Host "keys imported into secrets\keys.json - you can delete secrets\keys.env"
    }

    # Not while an older proxy keeps running: it can't read the file this may upgrade.
    if (-not $NoRestart) { & $apx accounts detect | Out-Host }

    # The dashboard checks for the widget executable when the proxy starts.
    if (-not $NoWidget) {
        $first = -not (Test-Path $widget)
        if (-not $first) { Start-Process $widget '--exit' -Wait }
        foreach ($f in 'AIUsageWidget.exe', 'AIUsageWidget.exe.config') {
            $dest = Join-Path $bin $f
            if (Test-Path $dest) {
                try { Remove-Item $dest -Force -ErrorAction Stop } catch { Rename-Item $dest "$f.old-$stamp" }
            }
            Move-Item (Join-Path $widgetNew $f) $dest
        }
        Remove-Item $widgetNew -Recurse -Force
    }

    if (-not $NoRestart) { & $apx start | Out-Host }
    & $apx status | Out-Host

    if (-not $NoWidget) {
        if (Test-Path -LiteralPath (Join-Path $env:LOCALAPPDATA 'AIUsageWidget\disabled')) {
            Write-Host 'AIUsageWidget is disabled. You can turn it on in the dashboard.'
        } else {
            # Shortcuts only the first time: later, "Start with Windows" in its menu is your choice.
            if ($first) { Start-Process $widget '--install' -Wait }
            Start-Process $widget
            Write-Host 'AIUsageWidget is running. Look for the ring in the system tray.'
        }
    }
}
finally { Pop-Location }
