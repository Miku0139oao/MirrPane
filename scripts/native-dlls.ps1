# Fetches, packs and fingerprints the prebuilt native DLLs (the OBS plugin
# MirrPaneOBS.dll and the DirectShow virtual camera MirrPaneVirtualCamera.dll).
#
# The two DLLs are built with MSVC by .github/workflows/native.yml, which
# publishes an immutable release asset per native source fingerprint and pins
# it in native-dlls.lock. package.ps1 and CI use the pinned archive by default,
# so changing Go code never needs the C/C++ toolchain; pass -RebuildNative to
# package.ps1 to compile the DLLs locally from source instead.
#
# Usage:
#   .\scripts\native-dlls.ps1                 fetch the pinned DLLs into
#                                             third_party\native-dlls\runtime-<sha16>
#                                             (verify archive SHA-256, per-file
#                                             SHA256SUMS and protocol identity)
#   .\scripts\native-dlls.ps1 -Force          re-download even when cached
#   .\scripts\native-dlls.ps1 -PassThru       also print the directory
#   .\scripts\native-dlls.ps1 -Fingerprint    print the native source fingerprint
#   .\scripts\native-dlls.ps1 -Pack [-GithubOutput]
#                                             pack obs-plugin\build and
#                                             virtual-camera\build outputs into
#                                             dist\native\MirrPane-native-<fp12>-win64.zip
#
# The fingerprint hashes every file that determines the DLLs: obs-plugin\src,
# obs-plugin\include, virtual-camera\src and both build.ps1 scripts.
param(
    [switch]$Force,
    [switch]$PassThru,
    [switch]$Fingerprint,
    [switch]$Pack,
    [switch]$GithubOutput
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$repoSlug = 'Miku0139oao/MirrPane'
$nativeRoot = Join-Path $root 'third_party\native-dlls'
$lockPath = Join-Path $root 'native-dlls.lock'
$nativeDlls = @('MirrPaneOBS.dll', 'MirrPaneVirtualCamera.dll')

function Get-NativeSourceFiles([string]$Root) {
    $files = [System.Collections.Generic.List[hashtable]]::new()
    foreach ($rel in 'obs-plugin\src', 'obs-plugin\include', 'virtual-camera\src') {
        $dir = Join-Path $Root $rel
        if (-not (Test-Path -LiteralPath $dir -PathType Container)) { continue }
        foreach ($f in @(Get-ChildItem -LiteralPath $dir -Recurse -File)) {
            $diskRel = $f.FullName.Substring($Root.Length + 1).Replace('\', '/')
            $files.Add(@{ key = $diskRel.ToLowerInvariant(); path = $f.FullName })
        }
    }
    foreach ($rel in 'obs-plugin\build.ps1', 'virtual-camera\build.ps1') {
        $full = Join-Path $Root $rel
        if (Test-Path -LiteralPath $full -PathType Leaf) {
            $files.Add(@{ key = $rel.Replace('\', '/').ToLowerInvariant(); path = $full })
        }
    }
    $arr = $files.ToArray()
    [Array]::Sort($arr, [System.Comparison[hashtable]]{ param($a, $b) [StringComparer]::Ordinal.Compare($a.key, $b.key) })
    return $arr
}

function Get-NativeFingerprint([string]$Root) {
    # Text sources are hashed with CRLF normalized to LF so the fingerprint
    # does not depend on core.autocrlf: a clone that checks the same commit
    # out with LF bytes gets the same fingerprint as the Windows runner.
    # Latin-1 maps every byte 0..255 to one char and back losslessly.
    $latin1 = [Text.Encoding]::GetEncoding(28591)
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $ms = [IO.MemoryStream]::new()
        $prefix = [Text.Encoding]::UTF8.GetBytes("MirrPane native DLL sources v2`n")
        $ms.Write($prefix, 0, $prefix.Length)
        foreach ($entry in (Get-NativeSourceFiles $Root)) {
            $name = [Text.Encoding]::UTF8.GetBytes("$($entry.key)`n")
            $ms.Write($name, 0, $name.Length)
            $text = $latin1.GetString([IO.File]::ReadAllBytes($entry.path)).Replace("`r`n", "`n")
            $bytes = $latin1.GetBytes($text)
            $hash = $sha.ComputeHash($bytes)
            $ms.Write($hash, 0, $hash.Length)
        }
        return ([BitConverter]::ToString($sha.ComputeHash($ms.ToArray())).Replace('-', '').ToLowerInvariant())
    }
    finally { $sha.Dispose() }
}

function Get-ProtocolPin {
    $source = Get-Content -LiteralPath (Join-Path $root 'backend\internal\obsfeed\obsfeed.go') -Raw
    if ($source -notmatch '(?m)^const Version uint32 = (\d+)\s*$') { throw 'obsfeed.Version pin missing in backend/internal/obsfeed/obsfeed.go' }
    $version = $Matches[1]
    if ($source -notmatch '(?m)^const Magic uint64 = (0x[0-9A-Fa-f]+)') { throw 'obsfeed.Magic pin missing in backend/internal/obsfeed/obsfeed.go' }
    $magic = $Matches[1].ToLowerInvariant()
    return @{ version = $version; magic = $magic }
}

function Read-NativeLock([string]$Path) {
    $lock = @{}
    foreach ($line in @(Get-Content -LiteralPath $Path)) {
        if ([string]::IsNullOrWhiteSpace($line) -or $line.TrimStart().StartsWith('#')) { continue }
        if ($line -notmatch '^([a-z0-9_]+)=(.+)$') { throw "native-dlls.lock: invalid line: $line" }
        $lock[$Matches[1]] = $Matches[2].Trim()
    }
    return $lock
}

function Test-NativeDir([string]$Dir) {
    $sums = Join-Path $Dir 'SHA256SUMS'
    if (-not (Test-Path -LiteralPath $sums -PathType Leaf)) { return $false }
    $recorded = @{}
    foreach ($line in @(Get-Content -LiteralPath $sums)) {
        if ([string]::IsNullOrWhiteSpace($line)) { continue }
        if ($line -cnotmatch '^([0-9a-f]{64})  (\S+)$') { return $false }
        $digest = $Matches[1]
        $name = $Matches[2]
        if ($name -cne [IO.Path]::GetFileName($name) -or $name -ceq 'SHA256SUMS') { return $false }
        $file = Join-Path $Dir $name
        if (-not (Test-Path -LiteralPath $file -PathType Leaf)) { return $false }
        if ((Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash.ToLowerInvariant() -cne $digest) { return $false }
        $recorded[$name] = $true
    }
    foreach ($dll in $nativeDlls) {
        if (-not $recorded.ContainsKey($dll)) { return $false }
    }
    return $true
}

function Assert-NativeProtocol([string[]]$Dlls) {
    $previousCGO = $env:CGO_ENABLED
    Push-Location (Join-Path $root 'backend')
    try {
        $env:CGO_ENABLED = '0'
        $out = & go run ./cmd/native-dll-check @Dlls 2>&1
        if ($LASTEXITCODE -ne 0) {
            throw ("native DLL protocol check failed:`n" + (($out | Out-String).Trim()))
        }
        Write-Host (($out | Out-String).Trim())
    }
    finally {
        Pop-Location
        $env:CGO_ENABLED = $previousCGO
    }
}

function Invoke-NativeFetch {
    if (-not (Test-Path -LiteralPath $lockPath -PathType Leaf)) {
        throw 'native-dlls.lock is missing: run the Native DLLs workflow (.github/workflows/native.yml) and pull the lock commit it pushes, or build locally with package.ps1 -RebuildNative'
    }
    $lock = Read-NativeLock $lockPath
    foreach ($key in 'fingerprint', 'protocol', 'magic', 'tag', 'asset', 'sha256') {
        if (-not $lock.ContainsKey($key)) { throw "native-dlls.lock: missing $key" }
    }
    $src = Get-ProtocolPin
    if ($lock.protocol -cne $src.version -or $lock.magic -cne $src.magic) {
        throw "native-dlls.lock pins protocol v$($lock.protocol) ($($lock.magic)) but the app speaks v$($src.version) ($($src.magic)): run the Native DLLs workflow to rebuild and repin, or build locally with package.ps1 -RebuildNative"
    }
    $fp = Get-NativeFingerprint $root
    if ($lock.fingerprint -cne $fp) {
        throw "the pinned prebuilt DLLs do not match the native sources in this tree (lock $($lock.fingerprint.Substring(0, [Math]::Min(12, $lock.fingerprint.Length))), tree $($fp.Substring(0, 12))): wait for the Native DLLs workflow to publish and pin a build of these sources, or build locally with package.ps1 -RebuildNative"
    }
    if ($lock.sha256 -notmatch '^[0-9a-f]{64}$') { throw 'native-dlls.lock: invalid sha256' }
    if ($lock.tag -cnotmatch '^native-dlls-[0-9a-f]{12}$') { throw "native-dlls.lock: unexpected tag $($lock.tag)" }
    if ($lock.asset -notmatch '^MirrPane-native-[0-9a-f]{12}-win64\.zip$') { throw "native-dlls.lock: unexpected asset name $($lock.asset)" }
    $dir = Join-Path $nativeRoot ('runtime-' + $lock.sha256.Substring(0, 16))
    if ($Force -or -not (Test-NativeDir $dir)) {
        if (-not (Test-Path -LiteralPath $nativeRoot)) { New-Item -ItemType Directory -Path $nativeRoot -Force | Out-Null }
        $stage = Join-Path $nativeRoot ('.download-' + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $stage -Force | Out-Null
        $zip = Join-Path $stage 'native.zip'
        $url = "https://github.com/$repoSlug/releases/download/$($lock.tag)/$($lock.asset)"
        Write-Host "fetching $($lock.asset) from $($lock.tag)"
        $downloaded = $false
        for ($attempt = 1; $attempt -le 3 -and -not $downloaded; $attempt++) {
            try {
                Invoke-WebRequest -Uri $url -OutFile $zip -Headers @{ 'User-Agent' = 'MirrPane-Native-Setup' } -UseBasicParsing
                $downloaded = $true
            }
            catch {
                if ($attempt -eq 3) { Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue; throw "download failed: $url ($($_.Exception.Message))" }
                Start-Sleep -Seconds $attempt
            }
        }
        $actual = (Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actual -cne $lock.sha256) {
            Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
            throw "native archive SHA-256 mismatch: $($lock.asset) hashes to $actual, native-dlls.lock pins $($lock.sha256); refusing to use changed upstream content"
        }
        Expand-Archive -LiteralPath $zip -DestinationPath $stage -Force
        Remove-Item -LiteralPath $zip -Force
        if (-not (Test-NativeDir $stage)) {
            Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
            throw "native archive $($lock.asset) is incomplete or its SHA256SUMS do not match the files inside"
        }
        if (Test-Path -LiteralPath $dir) { Remove-Item -LiteralPath $dir -Recurse -Force }
        Move-Item -LiteralPath $stage -Destination $dir
    }
    $dllPaths = @($nativeDlls | ForEach-Object { Join-Path $dir $_ })
    Assert-NativeProtocol $dllPaths
    Write-Host "Native DLLs ready at $dir"
    if ($PassThru) { Write-Output $dir }
}

function Invoke-NativePack {
    $obsDll = Join-Path $root 'obs-plugin\build\MirrPaneOBS.dll'
    $vcamDll = Join-Path $root 'virtual-camera\build\MirrPaneVirtualCamera.dll'
    foreach ($dll in $obsDll, $vcamDll) {
        if (-not (Test-Path -LiteralPath $dll -PathType Leaf)) {
            throw "missing native build output $dll; run .\obs-plugin\build.ps1 and .\virtual-camera\build.ps1 first"
        }
    }
    Assert-NativeProtocol @($obsDll, $vcamDll)
    $src = Get-ProtocolPin
    $fp = Get-NativeFingerprint $root
    $fp12 = $fp.Substring(0, 12)
    $commit = ''
    try {
        $commit = (@(& git -C $root rev-parse HEAD 2>$null) -join '').Trim()
        if ($LASTEXITCODE -ne 0) { $commit = '' }
    }
    catch { $commit = '' }
    $asset = "MirrPane-native-$fp12-win64.zip"
    $outDir = Join-Path $root 'dist\native'
    if (-not (Test-Path -LiteralPath $outDir)) { New-Item -ItemType Directory -Path $outDir -Force | Out-Null }
    $stage = Join-Path $outDir ('.stage-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $stage -Force | Out-Null
    try {
        Copy-Item -LiteralPath $obsDll -Destination (Join-Path $stage 'MirrPaneOBS.dll') -Force
        Copy-Item -LiteralPath $vcamDll -Destination (Join-Path $stage 'MirrPaneVirtualCamera.dll') -Force
        $info = @(
            'MirrPane native DLLs (MirrPaneOBS.dll, MirrPaneVirtualCamera.dll)'
            "fingerprint: $fp"
            "protocol: $($src.version)"
            "magic: $($src.magic)"
            "source_commit: $commit"
            "workflow: https://github.com/$repoSlug/blob/$commit/.github/workflows/native.yml"
        ) -join "`n"
        [IO.File]::WriteAllText((Join-Path $stage 'BUILDINFO.txt'), $info + "`n", [Text.UTF8Encoding]::new($false))
        $lines = foreach ($name in @('BUILDINFO.txt', 'MirrPaneOBS.dll', 'MirrPaneVirtualCamera.dll')) {
            '{0}  {1}' -f (Get-FileHash -LiteralPath (Join-Path $stage $name) -Algorithm SHA256).Hash.ToLowerInvariant(), $name
        }
        [IO.File]::WriteAllText((Join-Path $stage 'SHA256SUMS'), ($lines -join "`n") + "`n", [Text.ASCIIEncoding]::new())
        $zipPath = Join-Path $outDir $asset
        if (Test-Path -LiteralPath $zipPath) { Remove-Item -LiteralPath $zipPath -Force }
        Add-Type -AssemblyName System.IO.Compression
        $fs = [IO.File]::Open($zipPath, [IO.FileMode]::CreateNew)
        try {
            $zip = [IO.Compression.ZipArchive]::new($fs, [IO.Compression.ZipArchiveMode]::Create, $false)
            try {
                # Fixed entry order and timestamp so rebuilding the same DLLs
                # yields the same archive bytes.
                foreach ($name in @('MirrPaneOBS.dll', 'MirrPaneVirtualCamera.dll', 'BUILDINFO.txt', 'SHA256SUMS')) {
                    $entry = $zip.CreateEntry($name, [IO.Compression.CompressionLevel]::Optimal)
                    $entry.LastWriteTime = [DateTimeOffset]::new(2000, 1, 1, 0, 0, 0, [TimeSpan]::Zero)
                    $out = $entry.Open()
                    try {
                        $bytes = [IO.File]::ReadAllBytes((Join-Path $stage $name))
                        $out.Write($bytes, 0, $bytes.Length)
                    }
                    finally { $out.Dispose() }
                }
            }
            finally { $zip.Dispose() }
        }
        finally { $fs.Dispose() }
        $hash = (Get-FileHash -LiteralPath $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
        [IO.File]::WriteAllText("$zipPath.sha256", "$hash  $asset`n", [Text.ASCIIEncoding]::new())
        $summary = @(
            "fingerprint=$fp"
            "protocol=$($src.version)"
            "magic=$($src.magic)"
            "asset=$asset"
            "sha256=$hash"
            "path=$zipPath"
        )
        foreach ($line in $summary) { Write-Output $line }
        if ($GithubOutput) {
            if (-not $env:GITHUB_OUTPUT) { throw '-GithubOutput needs GITHUB_OUTPUT to be set' }
            Add-Content -LiteralPath $env:GITHUB_OUTPUT -Value $summary -Encoding utf8
        }
        Write-Host "packed $zipPath ($hash)"
    }
    finally {
        Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
    }
}

if ($Fingerprint) {
    Write-Output (Get-NativeFingerprint $root)
    exit 0
}
if ($Pack) {
    Invoke-NativePack
    exit 0
}
Invoke-NativeFetch
