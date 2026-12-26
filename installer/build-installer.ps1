# Builds the per-user Windows installer (MirrPane-<version>-setup.exe).
#
# The payload is the packaged portable folder produced by package.ps1, so run
# that first. Inno Setup 6's command-line compiler (ISCC.exe) is required; the
# CI and Release workflows install the pinned Inno Setup 6.7.3 with
# scripts\install-inno-setup.ps1, and a local machine can get it with
#   winget install --id JRSoftware.InnoSetup -e
# (Inno Setup 6.7.x is required; 6.7.3 is the tested pin).
#
# Usage:
#   .\installer\build-installer.ps1 -Version <version> [-SourceDir <dir>] [-Iscc <path>]
#
# For the isolated installer smoke test (scripts\test-installer.ps1) the same
# script can emit a test-only installer into another folder, with a separate
# output file name and extra ISPP defines (AppId, AppName, RunValueName,
# VcamClsid, ...):
#   .\installer\build-installer.ps1 -Version 0.0.0-ci -SourceDir <dir> `
#       -OutputDir <dir> -OutputBaseFilename <name> -Define AppId=...,AppName=...

param(
    [Parameter(Mandatory = $true)][string]$Version,
    [string]$SourceDir = "",
    [string]$Iscc = "",
    [string]$OutputDir = "",
    [string]$OutputBaseFilename = "",
    [string[]]$Define = @()
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

if ($Version -notmatch '^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$') { throw "invalid release version: $Version" }
if ([string]::IsNullOrWhiteSpace($SourceDir)) { $SourceDir = Join-Path $root "dist\鏡屏-$Version" }
$SourceDir = [IO.Path]::GetFullPath($SourceDir)
foreach ($required in 'MirrPane.exe', 'ffmpeg\avcodec-63.dll') {
    if (-not (Test-Path -LiteralPath (Join-Path $SourceDir $required) -PathType Leaf)) {
        throw "packaged build missing at ${SourceDir}: run package.ps1 -Version $Version first"
    }
}
if ([string]::IsNullOrWhiteSpace($OutputDir)) { $OutputDir = Join-Path $root 'dist' }
$OutputDir = [IO.Path]::GetFullPath($OutputDir)
if ([string]::IsNullOrWhiteSpace($OutputBaseFilename)) { $OutputBaseFilename = "MirrPane-$Version-setup" }
if ($OutputBaseFilename -notmatch '^[A-Za-z0-9._-]+$') {
    throw "invalid output base filename: $OutputBaseFilename (letters, digits, dot, underscore and hyphen only)"
}
foreach ($item in $Define) {
    if ($item -notmatch '^[A-Za-z_][A-Za-z0-9_]*=[^\r\n]*$') {
        throw "invalid ISPP define: $item (expected Name=Value)"
    }
    if ($item -match '^[A-Za-z_][A-Za-z0-9_]*=(AppVersion|SourceDir|OutputBaseFilename)=') {
        throw "ISPP define overrides a parameter-controlled value: $item"
    }
}

if ([string]::IsNullOrWhiteSpace($Iscc)) {
    $candidates = @(
        (Join-Path $env:LOCALAPPDATA 'Programs\Inno Setup 6\ISCC.exe'),
        (Join-Path ${env:ProgramFiles(x86)} 'Inno Setup 6\ISCC.exe'),
        (Join-Path $env:ProgramFiles 'Inno Setup 6\ISCC.exe')
    )
    foreach ($candidate in $candidates) {
        if ($candidate -and (Test-Path -LiteralPath $candidate -PathType Leaf)) { $Iscc = $candidate; break }
    }
}
if ([string]::IsNullOrWhiteSpace($Iscc) -or -not (Test-Path -LiteralPath $Iscc -PathType Leaf)) {
    throw 'ISCC.exe (Inno Setup 6) not found; run scripts\install-inno-setup.ps1, install it with winget install --id JRSoftware.InnoSetup -e, or pass -Iscc'
}
if (-not (Test-Path -LiteralPath $OutputDir)) { New-Item -ItemType Directory -Path $OutputDir -Force | Out-Null }

$isccArgs = @(
    "/DAppVersion=$Version"
    "/DSourceDir=$SourceDir"
    "/DOutputBaseFilename=$OutputBaseFilename"
    "/O$OutputDir"
)
foreach ($item in $Define) { $isccArgs += "/D$item" }
$isccArgs += (Join-Path $PSScriptRoot 'MirrPane.iss')
& $Iscc @isccArgs
if ($LASTEXITCODE -ne 0) { throw "Inno Setup compiler failed with exit code $LASTEXITCODE" }

$setup = Join-Path $OutputDir "$OutputBaseFilename.exe"
if (-not (Test-Path -LiteralPath $setup -PathType Leaf)) { throw "installer missing at $setup" }
$hash = (Get-FileHash -LiteralPath $setup -Algorithm SHA256).Hash.ToLowerInvariant()
# LF (not Set-Content's CRLF) so sha256sum -c accepts the sidecar as-is.
$setupName = Split-Path -Leaf $setup
[IO.File]::WriteAllText("$setup.sha256", "$hash  $setupName`n", [Text.ASCIIEncoding]::new())
$size = (Get-Item -LiteralPath $setup).Length / 1MB
Write-Host ("wrote {0} ({1:N0} MB)" -f $setup, $size)
Write-Host ("SHA256 {0}  {1}" -f $hash, $setupName)
