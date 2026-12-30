# Builds the per-user Windows installer (MirrPane-<version>-setup.exe).
#
# The installer and its uninstaller (unins000.exe) are pure-Go MyGo programs
# in backend/cmd/mirrpane-setup and backend/cmd/mirrpane-unsetup. No external
# installer toolchain (Inno Setup etc.) is needed: only the Go toolchain and
# the packaged portable folder produced by package.ps1.
#
# What this script does:
#   1. builds the uninstaller (mygo_noinspector nethttpomithttp2, windowsgui),
#   2. zips the packaged payload folder plus unins000.exe into
#      backend/cmd/mirrpane-setup/payload.zip (removed again on exit),
#   3. builds the installer with the payload embedded (-tags installer_payload)
#      and publishes MirrPane-<version>-setup.exe and its .sha256 sidecar.
#
# Usage:
#   .\installer\build-installer.ps1 -Version <version> [-SourceDir <dir>] [-OutputDir <dir>] [-OutputBaseFilename <name>]
#
# Identity overrides for the isolated smoke test (scripts\test-installer.ps1)
# are passed as -Define Name=Value and baked in through -ldflags -X, so a test
# installer never touches a real MirrPane installation's registry keys,
# shortcuts or update events. Supported names: AppId, AppName, RunValueName,
# VcamClsid, VcamInstanceClsid, LegacyUpdateQuitEvent, TestInstaller.
#   .\installer\build-installer.ps1 -Version 0.0.0-ci -SourceDir <dir> `
#       -OutputDir <dir> -OutputBaseFilename <name> -Define AppId={...},AppName=...

param(
    [Parameter(Mandatory = $true)][string]$Version,
    [string]$SourceDir = "",
    # Accepted for compatibility with older command lines; Inno Setup is no
    # longer used, so the value is ignored.
    [string]$Iscc = "",
    [string]$OutputDir = "",
    [string]$OutputBaseFilename = "",
    [string[]]$Define = @()
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$backend = Join-Path $root 'backend'

if ($Version -notmatch '^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$') { throw "invalid release version: $Version" }
if ([string]::IsNullOrWhiteSpace($SourceDir)) { $SourceDir = Join-Path $root "dist\鏡屏-$Version" }
$SourceDir = [IO.Path]::GetFullPath($SourceDir)
$requiredPayload = @(
    'MirrPane.exe',
    'obs-plugin\MirrPaneOBS.dll',
    'virtual-camera\MirrPaneVirtualCamera.dll',
    'ffmpeg\avutil-61.dll',
    'ffmpeg\swresample-7.dll',
    'ffmpeg\swscale-10.dll',
    'ffmpeg\avcodec-63.dll',
    'ffmpeg\SHA256SUMS',
    'LICENSE',
    'COPYING'
)
foreach ($required in $requiredPayload) {
    if (-not (Test-Path -LiteralPath (Join-Path $SourceDir $required) -PathType Leaf)) {
        throw "packaged build missing at ${SourceDir} ($required): run package.ps1 -Version $Version first"
    }
}
if ([string]::IsNullOrWhiteSpace($OutputDir)) { $OutputDir = Join-Path $root 'dist' }
$OutputDir = [IO.Path]::GetFullPath($OutputDir)
if ([string]::IsNullOrWhiteSpace($OutputBaseFilename)) { $OutputBaseFilename = "MirrPane-$Version-setup" }
if ($OutputBaseFilename -notmatch '^[A-Za-z0-9._-]+$') {
    throw "invalid output base filename: $OutputBaseFilename (letters, digits, dot, underscore and hyphen only)"
}
if (-not (Test-Path -LiteralPath $OutputDir)) { New-Item -ItemType Directory -Path $OutputDir -Force | Out-Null }

# Map the supported identity overrides onto the ldflags -X variables of
# internal/setup (see identity.go).
$identityVars = @{
    AppId                 = 'AppID'
    AppName               = 'AppName'
    RunValueName          = 'RunValueName'
    VcamClsid             = 'VcamClsid'
    VcamInstanceClsid     = 'VcamInstanceClsid'
    LegacyUpdateQuitEvent = 'LegacyUpdateQuitEvent'
    TestInstaller         = 'TestInstaller'
}
$setupPackage = 'github.com/Miku0139oao/MirrPane/backend/internal/setup'
$ldParts = @('-s', '-w', '-H', 'windowsgui', "-X main.appVersion=$Version")
foreach ($item in $Define) {
    if ($item -notmatch '^([A-Za-z_][A-Za-z0-9_]*)=(.*)$') {
        throw "invalid define: $item (expected Name=Value)"
    }
    $name = $Matches[1]
    $value = $Matches[2]
    if (-not $identityVars.ContainsKey($name)) {
        throw "unsupported define: $name (supported: $($identityVars.Keys -join ', '))"
    }
    if ($value -match "[\s']") {
        throw "invalid value for ${name}: whitespace and single quotes are not allowed in identity overrides"
    }
    $ldParts += '-X'
    $ldParts += "$setupPackage.$($identityVars[$name])=$value"
}
$ldflags = $ldParts -join ' '

function New-PayloadZip {
    # Reproducible archive of the packaged folder plus the uninstaller: entries
    # sorted by relative path, one fixed timestamp (same convention as
    # package.ps1). User-data folders a local dist folder may hold are never
    # packed into the installer.
    param([string]$Source, [string]$ExtraFile, [string]$ExtraName, [string]$Destination)
    Add-Type -AssemblyName System.IO.Compression
    $prefix = [IO.Path]::GetFullPath($Source).TrimEnd('\', '/') + '\'
    $entries = [System.Collections.Generic.SortedDictionary[string, string]]::new([StringComparer]::Ordinal)
    $skipTop = @('config', 'logs', 'screenshots', 'recordings')
    foreach ($file in @(Get-ChildItem -LiteralPath $Source -Recurse -File -Force)) {
        $relative = $file.FullName.Substring($prefix.Length).Replace('\', '/')
        $top = ($relative -split '/')[0]
        if ($skipTop -contains $top) { continue }
        if ($relative -ieq $ExtraName) { throw "payload already contains $relative" }
        $entries[$relative] = $file.FullName
    }
    $entries[$ExtraName] = $ExtraFile
    $fixedTime = [DateTimeOffset]::new(2000, 1, 1, 0, 0, 0, [TimeSpan]::Zero)
    $stream = [IO.File]::Open($Destination, [IO.FileMode]::CreateNew)
    $script:ownsPayloadZip = $true
    try {
        $archive = [IO.Compression.ZipArchive]::new($stream, [IO.Compression.ZipArchiveMode]::Create, $false)
        try {
            foreach ($entry in $entries.GetEnumerator()) {
                $zipEntry = $archive.CreateEntry($entry.Key, [IO.Compression.CompressionLevel]::SmallestSize)
                $zipEntry.LastWriteTime = $fixedTime
                $input = [IO.File]::OpenRead($entry.Value)
                try {
                    $output = $zipEntry.Open()
                    try { $input.CopyTo($output) }
                    finally { $output.Dispose() }
                }
                finally { $input.Dispose() }
            }
        }
        finally { $archive.Dispose() }
    }
    finally { $stream.Dispose() }
}

$payloadZip = Join-Path $backend 'cmd\mirrpane-setup\payload.zip'
$script:ownsPayloadZip = $false
$tempRoot = Join-Path ([IO.Path]::GetTempPath()) ("mirrpane-installer-build-{0}" -f [guid]::NewGuid().ToString('N'))
$setupOut = Join-Path $OutputDir "$OutputBaseFilename.exe"
$previousCGO = $env:CGO_ENABLED
$previousGOFLAGS = $env:GOFLAGS
try {
    if (Test-Path -LiteralPath $payloadZip) {
        throw "payload.zip already exists at $payloadZip; another build-installer.ps1 run may be in progress"
    }
    New-Item -ItemType Directory -Path $tempRoot -Force | Out-Null
    $uninstaller = Join-Path $tempRoot 'unins000.exe'

    Push-Location $backend
    try {
        $env:CGO_ENABLED = '0'
        $env:GOFLAGS = '-mod=readonly'

        & go build -trimpath -tags 'mygo_noinspector nethttpomithttp2' -ldflags $ldflags -o $uninstaller ./cmd/mirrpane-unsetup
        if ($LASTEXITCODE -ne 0) { throw "uninstaller build failed with exit code $LASTEXITCODE" }
        if (-not (Test-Path -LiteralPath $uninstaller -PathType Leaf)) { throw "uninstaller build produced no file: $uninstaller" }

        New-PayloadZip -Source $SourceDir -ExtraFile $uninstaller -ExtraName 'unins000.exe' -Destination $payloadZip

        $setupTemp = Join-Path $tempRoot "$OutputBaseFilename.exe"
        & go build -trimpath -tags 'installer_payload mygo_noinspector nethttpomithttp2' -ldflags $ldflags -o $setupTemp ./cmd/mirrpane-setup
        if ($LASTEXITCODE -ne 0) { throw "installer build failed with exit code $LASTEXITCODE" }
        if (-not (Test-Path -LiteralPath $setupTemp -PathType Leaf)) { throw "installer build produced no file: $setupTemp" }
        Move-Item -LiteralPath $setupTemp -Destination $setupOut -Force
    }
    finally {
        Pop-Location
    }
}
finally {
    $env:CGO_ENABLED = $previousCGO
    $env:GOFLAGS = $previousGOFLAGS
    if ($script:ownsPayloadZip -and (Test-Path -LiteralPath $payloadZip)) { Remove-Item -LiteralPath $payloadZip -Force -ErrorAction SilentlyContinue }
    if (Test-Path -LiteralPath $tempRoot) { Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue }
}

$setup = $setupOut
if (-not (Test-Path -LiteralPath $setup -PathType Leaf)) { throw "installer missing at $setup" }
$hash = (Get-FileHash -LiteralPath $setup -Algorithm SHA256).Hash.ToLowerInvariant()
# LF (not Set-Content's CRLF) so sha256sum -c accepts the sidecar as-is.
$setupName = Split-Path -Leaf $setup
[IO.File]::WriteAllText("$setup.sha256", "$hash  $setupName`n", [Text.ASCIIEncoding]::new())
$size = (Get-Item -LiteralPath $setup).Length / 1MB
Write-Host ("wrote {0} ({1:N0} MB)" -f $setup, $size)
Write-Host ("SHA256 {0}  {1}" -f $hash, $setupName)
