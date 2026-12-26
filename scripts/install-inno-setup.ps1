# Installs the pinned Inno Setup compiler (ISCC.exe) used to build the MirrPane
# installer. CI and Release call this before installer\build-installer.ps1 so
# both workflows compile with the same compiler version, verified by SHA-256
# from the official GitHub release.
#
# The pinned release is Inno Setup 6.7.3 (the 6.x line; Inno Setup 7 is a
# separate product and is not used). When a matching 6.7.3 installation is
# already present (for example on a developer machine), it is reused and
# nothing is downloaded or installed.
#
# Usage:
#   .\scripts\install-inno-setup.ps1            install or reuse 6.7.3
#   .\scripts\install-inno-setup.ps1 -PassThru  also print the ISCC.exe path
#
# Local development machines can also install it interactively with
#   winget install --id JRSoftware.InnoSetup -e
# (check that the installed version is the pinned one, or run this script).

param(
    [switch]$PassThru
)

$ErrorActionPreference = 'Stop'

$pinnedVersion = '6.7.3'
$pinnedUrl = 'https://github.com/jrsoftware/issrc/releases/download/is-6_7_3/innosetup-6.7.3.exe'
# GitHub release asset digest for innosetup-6.7.3.exe (sha256:9c73c3...).
$pinnedSha256 = '9c73c3bae7ed48d44112a0f48e66742c00090bdb5bef71d9d3c056c66e97b732'

function Find-AllIscc {
    $found = @()
    foreach ($candidate in @(
            (Join-Path $env:LOCALAPPDATA 'Programs\Inno Setup 6\ISCC.exe'),
            (Join-Path ${env:ProgramFiles(x86)} 'Inno Setup 6\ISCC.exe'),
            (Join-Path $env:ProgramFiles 'Inno Setup 6\ISCC.exe')
        )) {
        if ($candidate -and (Test-Path -LiteralPath $candidate -PathType Leaf)) {
            $resolved = [IO.Path]::GetFullPath($candidate)
            if ($found -notcontains $resolved) { $found += $resolved }
        }
    }
    return $found
}

function Find-PinnedIscc {
    foreach ($candidate in @(Find-AllIscc)) {
        if ((Get-InnoSetupVersion $candidate) -ceq $pinnedVersion) { return $candidate }
    }
    return $null
}

function Get-InnoSetupVersion([string]$IsccPath) {
    # ISCC.exe itself carries no version resource; the uninstaller beside it
    # records the installed Inno Setup version.
    $dir = Split-Path -Parent $IsccPath
    $unins = Join-Path $dir 'unins000.exe'
    if (Test-Path -LiteralPath $unins -PathType Leaf) {
        $info = (Get-Item -LiteralPath $unins).VersionInfo
        foreach ($value in @($info.ProductVersion, $info.FileVersion)) {
            if ($value -and $value -match '^[0-9]+(\.[0-9]+)+') { return $Matches[0] }
        }
    }
    foreach ($root in @(
        'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall',
        'HKLM:\Software\Microsoft\Windows\CurrentVersion\Uninstall',
        'HKLM:\Software\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall'
    )) {
        foreach ($key in @(Get-ChildItem -LiteralPath $root -ErrorAction SilentlyContinue)) {
            $props = Get-ItemProperty -LiteralPath $key.PSPath -ErrorAction SilentlyContinue
            if (-not $props -or -not $props.DisplayName -or -not $props.InstallLocation) { continue }
            if ($props.DisplayName -notlike 'Inno Setup version 6*') { continue }
            try {
                if ([IO.Path]::GetFullPath([string]$props.InstallLocation).TrimEnd('\') -ine $dir.TrimEnd('\')) { continue }
            }
            catch { continue }
            if ($props.DisplayVersion) { return [string]$props.DisplayVersion }
        }
    }
    return ''
}

$iscc = Find-PinnedIscc
if ($iscc) {
    Write-Host "Inno Setup $pinnedVersion already installed at $iscc"
    if ($PassThru) { Write-Output $iscc }
    exit 0
}
foreach ($candidate in @(Find-AllIscc)) {
    Write-Host "found Inno Setup $(Get-InnoSetupVersion $candidate) at $candidate; installing pinned $pinnedVersion"
}

$tempDir = Join-Path ([IO.Path]::GetTempPath()) ('MirrPane-inno-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tempDir -Force | Out-Null
try {
    $installer = Join-Path $tempDir 'innosetup.exe'
    Write-Host "downloading Inno Setup $pinnedVersion"
    Invoke-WebRequest -Uri $pinnedUrl -OutFile $installer -Headers @{ 'User-Agent' = 'MirrPane-Inno-Setup' } -UseBasicParsing
    $actual = (Get-FileHash -LiteralPath $installer -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -cne $pinnedSha256) {
        throw "Inno Setup installer SHA-256 mismatch: $actual, expected $pinnedSha256; refusing to run changed upstream content"
    }
    $process = Start-Process -FilePath $installer -ArgumentList '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', '/SP-' -PassThru -Wait
    if ($process.ExitCode -ne 0) { throw "Inno Setup installer failed with exit code $($process.ExitCode)" }
}
finally {
    if (Test-Path -LiteralPath $tempDir) {
        Remove-Item -LiteralPath $tempDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}

$iscc = Find-PinnedIscc
if (-not $iscc) {
    $other = @(Find-AllIscc | ForEach-Object { "$_ ($(Get-InnoSetupVersion $_))" }) -join ', '
    throw "Inno Setup $pinnedVersion installed but no ISCC.exe reporting that version was found (found: $other)"
}
Write-Host "Inno Setup $pinnedVersion ready at $iscc"
if ($PassThru) { Write-Output $iscc }
