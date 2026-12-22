<#
.SYNOPSIS
  Build AIUsageWidget.exe into a folder and print its path.
.DESCRIPTION
  Uses the C# compiler that is part of Windows (.NET Framework 4.8), so nothing needs installing.
  A running widget locks its exe: run "AIUsageWidget.exe --exit" before building over it.
#>
[CmdletBinding()]
param([Parameter(Mandatory = $true)][string]$Out)

$ErrorActionPreference = 'Stop'
$csc = Join-Path $env:WINDIR 'Microsoft.NET\Framework64\v4.0.30319\csc.exe'
if (-not (Test-Path $csc)) { throw "C# compiler not found: $csc" }
Add-Type -AssemblyName System.Drawing

# The exe's icon: the tray ring at 70%, one PNG per size.
function Write-RingIcon([string]$path) {
    $pngs = @(foreach ($size in 16, 20, 24, 32, 48, 64, 256) {
        $bmp = New-Object Drawing.Bitmap($size, $size)
        $g = [Drawing.Graphics]::FromImage($bmp)
        $g.SmoothingMode = [Drawing.Drawing2D.SmoothingMode]::AntiAlias
        $t = [single]($size * 0.2); $o = [single]($t / 2 + 0.5); $d = [single]($size - 2 * $o)
        $track = New-Object Drawing.Pen([Drawing.Color]::FromArgb(120, 150, 150, 158), $t)
        $arc = New-Object Drawing.Pen([Drawing.ColorTranslator]::FromHtml('#5B9BF0'), $t)
        $g.DrawEllipse($track, $o, $o, $d, $d)
        $g.DrawArc($arc, $o, $o, $d, $d, -90, 252)
        $ms = New-Object IO.MemoryStream
        $bmp.Save($ms, [Drawing.Imaging.ImageFormat]::Png)
        $track.Dispose(); $arc.Dispose(); $g.Dispose(); $bmp.Dispose()
        [pscustomobject]@{ Size = $size; Bytes = $ms.ToArray() }
    })
    $w = New-Object IO.BinaryWriter([IO.File]::Create($path))
    try {
        $w.Write([uint16]0); $w.Write([uint16]1); $w.Write([uint16]$pngs.Count)
        $offset = 6 + 16 * $pngs.Count
        foreach ($p in $pngs) {
            $w.Write([byte]($p.Size % 256)); $w.Write([byte]($p.Size % 256))   # 0 means 256
            $w.Write([uint16]0); $w.Write([uint16]1); $w.Write([uint16]32)
            $w.Write([uint32]$p.Bytes.Length); $w.Write([uint32]$offset)
            $offset += $p.Bytes.Length
        }
        foreach ($p in $pngs) { $w.Write([byte[]]$p.Bytes) }
    } finally { $w.Close() }
}

# Naming Windows 10 as supported is what lets the .config file turn on per-monitor DPI.
$manifest = @'
<?xml version="1.0" encoding="utf-8"?>
<assembly manifestVersion="1.0" xmlns="urn:schemas-microsoft-com:asm.v1">
  <assemblyIdentity version="1.0.0.0" name="AIUsageWidget"/>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3"><security><requestedPrivileges>
    <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
  </requestedPrivileges></security></trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1"><application>
    <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
  </application></compatibility>
</assembly>
'@

New-Item -ItemType Directory -Force $Out | Out-Null
$Out = (Resolve-Path $Out).ProviderPath
$exe = Join-Path $Out 'AIUsageWidget.exe'
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('aiusagewidget-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory $tmp | Out-Null
try {
    # Built aside first, so a failed build leaves the working exe alone.
    $ico = Join-Path $tmp 'widget.ico'
    $new = Join-Path $tmp 'AIUsageWidget.exe'
    $man = Join-Path $tmp 'widget.manifest'
    Write-RingIcon $ico
    Set-Content -Path $man -Value $manifest -Encoding UTF8
    & $csc /nologo /noconfig /target:winexe /optimize+ /codepage:65001 "/win32icon:$ico" "/win32manifest:$man" "/out:$new" `
        /r:System.dll /r:System.Core.dll /r:System.Drawing.dll /r:System.Windows.Forms.dll /r:System.Web.Extensions.dll `
        (Join-Path $PSScriptRoot 'AIUsageWidget.cs') | Out-Host
    if ($LASTEXITCODE -ne 0) { throw 'The widget did not compile.' }
    Copy-Item $new $exe -Force
    Copy-Item (Join-Path $PSScriptRoot 'AIUsageWidget.exe.config') "$exe.config" -Force
}
finally { Remove-Item $tmp -Recurse -Force }
$exe
