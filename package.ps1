# Builds the portable release folder, its zip, and its SHA256 checksum.
#
# The deliverable is a folder that runs where it is unzipped: no installer, no
# registry keys, no system-wide runtimes. Everything the program needs travels
# with it. The MyGo UI and the AirPlay receiver are one executable: the UI
# re-executes itself with --airplayd, so only FFmpeg's shared libraries ship
# beside it in ffmpeg\.
#
# The default version comes from the repository's VERSION file. An explicit
# -Version is allowed for CI and for uniquely named test builds.
#
# Usage:  .\package.ps1 [-Version <version>] [-Lite] [-SkipBuild] [-RebuildNative]
#
# The native components (obs-plugin\MirrPaneOBS.dll and
# virtual-camera\MirrPaneVirtualCamera.dll) come from the pinned prebuilt
# archive (native-dlls.lock, published by .github/workflows/native.yml and
# fetched with scripts\native-dlls.ps1) by default, so packaging needs no
# MSVC C++ toolchain and no prior native build. -RebuildNative compiles both
# DLLs locally from obs-plugin\ and virtual-camera\ with the MSVC Build Tools
# (running their self-tests) and stages those outputs instead. Either way the
# DLLs' shared-memory protocol identity is checked against the Go app before
# anything is staged.
#
# -Lite stages a portable build without FFmpeg's shared libraries (about 8 MB
# instead of 10 MB); the receiver downloads the pinned, SHA-256-verified runtime
# into ffmpeg\ on first launch, so that build needs a network connection
# once. Both editions install side by side in differently named folders.
#
# Every build runs inside a unique dist\.staging folder, so no shared
# backend\*.exe is overwritten. Go's content-addressed build
# cache already reuses unchanged work; -SkipBuild is accepted for compatibility
# with older command lines but no longer skips the (cached) builds.
#
# The zip is written from the clean staging tree. Entries are sorted by their
# relative path and stamped with one fixed timestamp, so packaging the same
# inputs (same commit, same pinned FFmpeg and native DLLs) produces the same
# archive bytes and SHA-256; the checksum is still computed from the written
# file as usual. The archive, its checksum, and the unpacked folder are
# prepared aside and then published as one set: if any step fails (including a
# locked existing .sha256 or .zip), the previous complete set is restored. A
# lock file serializes concurrent runs. An existing unpacked install is moved
# aside (never deleted when it holds user data), the clean stage is renamed
# into place, and its config, logs, screenshots, and unknown files (including
# additions inside a pre-merge backend\ folder) are carried over.

param(
    [string]$Version = "",
    [switch]$Lite,
    [switch]$SkipBuild,
    [switch]$RebuildNative
)

$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot
$versionFile = Join-Path $root 'VERSION'
if ([string]::IsNullOrWhiteSpace($Version)) {
    if (-not (Test-Path -LiteralPath $versionFile -PathType Leaf)) { throw 'VERSION file missing' }
    $Version = (Get-Content -LiteralPath $versionFile -Raw).Trim()
}
if ($Version -notmatch '^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$') { throw "invalid release version: $Version" }

$appName = '鏡屏'
$edition = if ($Lite) { '-lite' } else { '' }
$distRoot = Join-Path $root 'dist'
$finalDir = Join-Path $distRoot "$appName-$Version$edition"
$zip = Join-Path $distRoot "MirrPane-$Version-win64$edition.zip"
$shaFile = "$zip.sha256"
$stagingParent = Join-Path $distRoot '.staging'
$stage = Join-Path $stagingParent ("{0}-{1}{2}-{3}" -f $appName, $Version, $edition, [guid]::NewGuid().ToString('N'))

$uiExe = Join-Path $stage 'MirrPane.exe'
$stageFfmpeg = Join-Path $stage 'ffmpeg'
$stageCopying = Join-Path $stage 'COPYING'
$stageObsPlugin = Join-Path $stage 'obs-plugin\MirrPaneOBS.dll'
$stageVircam = Join-Path $stage 'virtual-camera\MirrPaneVirtualCamera.dll'
$ffmpegDlls = 'avutil-61.dll', 'swresample-7.dll', 'swscale-10.dll', 'avcodec-63.dll'

# Resolve the native DLLs once: the pinned prebuilt archive by default, or a
# local MSVC build with -RebuildNative. Both are checked for the shared-memory
# protocol identity the Go app expects before anything is staged.
function Resolve-NativeDlls {
    if ($RebuildNative) {
        & (Join-Path $root 'obs-plugin\build.ps1')
        if ($LASTEXITCODE -ne 0) { throw 'OBS plugin build failed' }
        & (Join-Path $root 'virtual-camera\build.ps1')
        if ($LASTEXITCODE -ne 0) { throw 'virtual camera build failed' }
        $obs = Join-Path $root 'obs-plugin\build\MirrPaneOBS.dll'
        $vcam = Join-Path $root 'virtual-camera\build\MirrPaneVirtualCamera.dll'
        $info = @{ origin = 'source'; sourceCommit = ''; tag = ''; asset = '' }
    }
    else {
        $nativeDir = @(& (Join-Path $root 'scripts\native-dlls.ps1') -PassThru)[-1]
        if (-not $nativeDir -or -not (Test-Path -LiteralPath ([string]$nativeDir) -PathType Container)) {
            throw 'scripts\native-dlls.ps1 did not report a native DLL directory'
        }
        $nativeDir = [string]$nativeDir
        $obs = Join-Path $nativeDir 'MirrPaneOBS.dll'
        $vcam = Join-Path $nativeDir 'MirrPaneVirtualCamera.dll'
        $lock = @{}
        foreach ($line in @(Get-Content -LiteralPath (Join-Path $root 'native-dlls.lock'))) {
            if ($line -match '^([a-z0-9_]+)=(.+)$') { $lock[$Matches[1]] = $Matches[2].Trim() }
        }
        $commit = ''
        $buildInfo = Join-Path $nativeDir 'BUILDINFO.txt'
        if (Test-Path -LiteralPath $buildInfo -PathType Leaf) {
            foreach ($line in @(Get-Content -LiteralPath $buildInfo)) {
                if ($line -match '^source_commit:\s*(\S+)$') { $commit = $Matches[1] }
            }
        }
        $info = @{ origin = 'prebuilt'; sourceCommit = $commit; tag = $lock['tag']; asset = $lock['asset'] }
    }
    $previousCGO = $env:CGO_ENABLED
    Push-Location (Join-Path $root 'backend')
    try {
        $env:CGO_ENABLED = '0'
        $out = & go run ./cmd/native-dll-check $obs $vcam 2>&1
        if ($LASTEXITCODE -ne 0) {
            throw ("native DLL protocol check failed; refusing to package:`n" + (($out | Out-String).Trim()))
        }
    }
    finally {
        Pop-Location
        $env:CGO_ENABLED = $previousCGO
    }
    $info.obs = $obs
    $info.vcam = $vcam
    return $info
}

if (-not (Test-Path -LiteralPath $distRoot)) { New-Item -ItemType Directory -Path $distRoot -Force | Out-Null }
$lockPath = Join-Path $distRoot '.package.lock'

Write-Host ("packaging {0} {1}{2}" -f $appName, $Version, $(if ($Lite) { ' (lite)' } else { '' }))
if ($SkipBuild) {
    Write-Warning '-SkipBuild is accepted for compatibility; builds still run in the clean staging folder through Go''s content-addressed cache.'
}

function Get-RunningUnder([string]$Directory) {
    # Matches processes whose executable lives anywhere below $Directory, so a
    # running UI and its self-re-executed receiver both protect the folder, and
    # processes that merely loaded a DLL from it: the DirectShow virtual camera
    # DLL is registered inside the install folder, so whichever app has the
    # camera open (a streaming program, ffmpeg, ...) holds a file there.
    $prefix = [IO.Path]::GetFullPath($Directory).TrimEnd('\', '/') + '\'
    $cimPaths = @{}
    try {
        foreach ($entry in @(Get-CimInstance Win32_Process -ErrorAction SilentlyContinue)) {
            if ($entry.ExecutablePath) { $cimPaths[[int]$entry.ProcessId] = $entry.ExecutablePath }
        }
    } catch { }
    $hits = @()
    foreach ($process in @(Get-Process -ErrorAction SilentlyContinue)) {
        $path = $null
        try { $path = $process.Path } catch { }
        if (-not $path) { $path = $cimPaths[[int]$process.Id] }
        $inUse = $false
        if ($path) {
            try { $resolved = [IO.Path]::GetFullPath($path) } catch { $resolved = $null }
            if ($resolved -and $resolved.StartsWith($prefix, [StringComparison]::OrdinalIgnoreCase)) { $inUse = $true }
        }
        if (-not $inUse) {
            try {
                foreach ($module in @($process.Modules)) {
                    if ($module.FileName -and $module.FileName.StartsWith($prefix, [StringComparison]::OrdinalIgnoreCase)) {
                        $inUse = $true
                        break
                    }
                }
            } catch { }
        }
        if ($inUse) { $hits += $process }
    }
    return $hits
}

function Assert-NoRunningInstall([string]$Directory) {
    if (-not (Test-Path -LiteralPath $Directory)) { return }
    $running = @(Get-RunningUnder $Directory)
    if ($running.Count -gt 0) {
        $names = ($running | ForEach-Object { "$($_.ProcessName) ($($_.Id))" }) -join ', '
        throw "refusing to replace $Directory while it is in use by $names; stop the app and any app using the virtual camera (such as a streaming program), or package a different -Version"
    }
}

function New-ReproducibleZip([string]$Source, [string]$Destination) {
    # Build the archive ourselves instead of ZipFile.CreateFromDirectory: that
    # helper stores file modification times and directory traversal order, so
    # two builds of identical files produced different archives. A sorted entry
    # list and one fixed timestamp make the output a pure function of the
    # staged file names and contents.
    Add-Type -AssemblyName System.IO.Compression
    $prefix = [IO.Path]::GetFullPath($Source).TrimEnd('\', '/') + '\'
    $entries = [System.Collections.Generic.SortedDictionary[string, string]]::new([StringComparer]::Ordinal)
    foreach ($file in @(Get-ChildItem -LiteralPath $Source -Recurse -File -Force)) {
        $relative = $file.FullName.Substring($prefix.Length).Replace('\', '/')
        $entries[$relative] = $file.FullName
    }
    # Fixed DOS timestamp (2000-01-01 00:00:00, stored as a local-clock value
    # independent of the machine's time zone; the same convention as
    # scripts/native-dlls.ps1 uses for the prebuilt DLL archive).
    $fixedTime = [DateTimeOffset]::new(2000, 1, 1, 0, 0, 0, [TimeSpan]::Zero)
    $stream = [IO.File]::Open($Destination, [IO.FileMode]::CreateNew)
    try {
        $archive = [IO.Compression.ZipArchive]::new($stream, [IO.Compression.ZipArchiveMode]::Create, $false)
        try {
            foreach ($entry in $entries.GetEnumerator()) {
                # SmallestSize is deflate level 9 (Compress-Archive's Optimal
                # stops at level 6), which saves about 0.2 MB on MirrPane.exe
                # alone.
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

function Copy-UserContent([string]$Source, [string]$Destination) {
    # Carries every user-owned item from an existing install into the freshly
    # staged tree. Release files are replaced; everything else is preserved.
    $preserved = $false
    $knownTop = @('MirrPane.exe', 'ffmpeg', 'obs-plugin', 'virtual-camera', 'backend', 'config', 'logs', 'screenshots', 'LICENSE', 'COPYING', 'README.txt', 'SOURCE.txt', 'THIRD_PARTY_LICENSES.txt')
    $knownBackend = @('airplayd.exe', 'COPYING', 'SHA256SUMS') + $ffmpegDlls

    foreach ($name in @('config', 'logs', 'screenshots')) {
        $sourceItem = Join-Path $Source $name
        if (-not (Test-Path -LiteralPath $sourceItem)) { continue }
        if (@(Get-ChildItem -LiteralPath $sourceItem -Force).Count -eq 0) { continue }
        $destinationItem = Join-Path $Destination $name
        New-Item -ItemType Directory -Path $destinationItem -Force | Out-Null
        if ($name -eq 'config') {
            # Pairing files must inherit the original private directory ACL as
            # soon as they exist, including before the next receiver launch.
            Set-Acl -LiteralPath $destinationItem -AclObject (Get-Acl -LiteralPath $sourceItem)
        }
        foreach ($child in @(Get-ChildItem -LiteralPath $sourceItem -Force)) {
            Copy-Item -LiteralPath $child.FullName -Destination $destinationItem -Recurse -Force
        }
        $preserved = $true
    }

    foreach ($item in @(Get-ChildItem -LiteralPath $Source -Force)) {
        if ($knownTop -contains $item.Name) { continue }
        Copy-Item -LiteralPath $item.FullName -Destination (Join-Path $Destination $item.Name) -Recurse -Force
        $preserved = $true
    }

    $sourceBackend = Join-Path $Source 'backend'
    if (Test-Path -LiteralPath $sourceBackend) {
        # Pre-merge installs kept the receiver and its runtime in backend\. The
        # downloaded lite runtime moves to the new root-level ffmpeg\ folder;
        # every other known release file there is obsolete.
        $legacyFfmpeg = Join-Path $sourceBackend 'ffmpeg'
        if (Test-Path -LiteralPath $legacyFfmpeg) {
            $destinationFfmpeg = Join-Path $Destination 'ffmpeg'
            New-Item -ItemType Directory -Path $destinationFfmpeg -Force | Out-Null
            foreach ($item in @(Get-ChildItem -LiteralPath $legacyFfmpeg -Force)) {
                $target = Join-Path $destinationFfmpeg $item.Name
                if (-not (Test-Path -LiteralPath $target)) {
                    Copy-Item -LiteralPath $item.FullName -Destination $target -Recurse -Force
                }
            }
        }
        foreach ($item in @(Get-ChildItem -LiteralPath $sourceBackend -Force)) {
            if ($item.Name -eq 'ffmpeg' -or $knownBackend -contains $item.Name) { continue }
            $destinationBackend = Join-Path $Destination 'backend'
            New-Item -ItemType Directory -Path $destinationBackend -Force | Out-Null
            Copy-Item -LiteralPath $item.FullName -Destination (Join-Path $destinationBackend $item.Name) -Recurse -Force
            $preserved = $true
        }
    }
    return $preserved
}

Assert-NoRunningInstall $finalDir

# One packaging run at a time per dist folder. Two runs for the same version
# must never interleave their zip/checksum/folder swaps.
$packageLock = $null
try {
    $packageLock = [IO.File]::Open($lockPath, [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
}
catch {
    throw "another package.ps1 run is publishing to $distRoot; wait for it to finish (lock: $lockPath)"
}

$published = $false
$tempZip = $null
$tempSha = $null
try {
    # --- build into the clean stage ------------------------------------------

    if (-not (Test-Path -LiteralPath $stagingParent)) { New-Item -ItemType Directory -Path $stagingParent -Force | Out-Null }
    New-Item -ItemType Directory -Path $stage -Force | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $stage 'logs') -Force | Out-Null

    # Native components first: the pinned prebuilt DLLs (verified against
    # native-dlls.lock and their protocol identity) or a local MSVC rebuild.
    $native = Resolve-NativeDlls

    Push-Location (Join-Path $root 'backend')
    try {
        $previousCGO = $env:CGO_ENABLED
        $previousGOFLAGS = $env:GOFLAGS
        $env:CGO_ENABLED = '0'
        # Keep the shared checkout's go.mod/go.sum untouched while packaging.
        $env:GOFLAGS = '-mod=readonly'
        try {
            # One value drives the UI's version footer, the exe stamp, and the
            # zip name. The same executable runs the receiver via --airplayd.
            # mygo_noinspector compiles the MyGo inspector out of shipped
            # builds, as `mygo build` release mode does: F12 and Ctrl+Shift+I
            # no longer open a developer panel for end users. Development
            # builds (`go build` without tags) keep it.
            # nethttpomithttp2 leaves net/http's bundled HTTP/2 client and
            # server out of the binary. Nothing here speaks HTTP/2: the CLI control
            # listener and live stream are plain HTTP/1.1 on loopback, and HTTPS
            # clients fall back to HTTP/1.1. It saves about 0.6 MB of exe
            # (about 0.45 MB compressed in the zip).
            go build -trimpath -tags "mygo_noinspector nethttpomithttp2" -ldflags "-s -w -H windowsgui -X main.appVersion=$Version" -o $uiExe ./cmd/mirrpane
            if ($LASTEXITCODE -ne 0) { throw 'MirrPane build failed' }
        }
        finally {
            $env:CGO_ENABLED = $previousCGO
            $env:GOFLAGS = $previousGOFLAGS
        }
    }
    finally { Pop-Location }

    # Stage the FFmpeg runtime the receiver loads. Full editions put the pinned
    # DLLs in ffmpeg\; the lite edition leaves that folder to the first launch.
    $ffmpegBin = & (Join-Path $root 'scripts\fetch-ffmpeg.ps1') -Pinned -PassThru
    if (-not $ffmpegBin) { throw 'FFmpeg runtime path was not reported' }
    $ffmpegBin = [string]$ffmpegBin
    Copy-Item -LiteralPath (Join-Path $ffmpegBin 'COPYING') -Destination $stageCopying -Force
    if (-not $Lite) {
        New-Item -ItemType Directory -Path $stageFfmpeg -Force | Out-Null
        foreach ($dll in $ffmpegDlls) {
            Copy-Item -LiteralPath (Join-Path $ffmpegBin $dll) -Destination (Join-Path $stageFfmpeg $dll) -Force
        }
        Copy-Item -LiteralPath (Join-Path $root 'backend\internal\ffmpeg\pinned-files.sha256') -Destination (Join-Path $stageFfmpeg 'SHA256SUMS') -Force
        Copy-Item -LiteralPath (Join-Path $ffmpegBin 'COPYING') -Destination (Join-Path $stageFfmpeg 'COPYING') -Force
    }

    # The MirrPane OBS plugin (shared-memory source). The settings' OBS card
    # installs it into %ProgramData%\obs-studio\plugins with one click.
    New-Item -ItemType Directory -Path (Split-Path -Parent $stageObsPlugin) -Force | Out-Null
    Copy-Item -LiteralPath $native.obs -Destination $stageObsPlugin -Force

    # The DirectShow virtual camera (shared-memory source filter). The
    # settings' virtual camera card registers it per user.
    New-Item -ItemType Directory -Path (Split-Path -Parent $stageVircam) -Force | Out-Null
    Copy-Item -LiteralPath $native.vcam -Destination $stageVircam -Force

    $required = @($uiExe, $stageCopying, $stageObsPlugin, $stageVircam)
    if (-not $Lite) {
        $required += (Join-Path $stageFfmpeg 'SHA256SUMS')
        foreach ($dll in $ffmpegDlls) { $required += Join-Path $stageFfmpeg $dll }
    }
    foreach ($file in $required) {
        if (-not (Test-Path -LiteralPath $file -PathType Leaf)) { throw "missing build output $file" }
    }

    # Ship the app licence and the runtime's LGPL text with exact source/asset
    # pointers next to the DLLs.
    Copy-Item -LiteralPath (Join-Path $root 'LICENSE') -Destination (Join-Path $stage 'LICENSE') -Force

    # Every Go module linked into the two executables, including transitive
    # dependencies and MyGo's bundled shader licence.
    & (Join-Path $root 'scripts\third-party-notices.ps1') -Output (Join-Path $stage 'THIRD_PARTY_LICENSES.txt') -Version $Version

    $runtimeManager = Get-Content -LiteralPath (Join-Path $root 'backend\internal\ffmpeg\runtime.go') -Raw
    if ($runtimeManager -notmatch '(?m)^\s*releaseTag\s*=\s*"([^"]+)"') { throw 'FFmpeg release pin missing' }
    $ffmpegTag = $Matches[1]
    if ($runtimeManager -notmatch '(?m)^\s*assetSHA256\s*=\s*"([0-9a-f]{64})"') { throw 'FFmpeg SHA256 pin missing' }
    $ffmpegDigest = $Matches[1]
    if ($runtimeManager -notmatch '(?m)^\s*assetName\s*=\s*"([^"]+)"') { throw 'FFmpeg assetName pin missing in runtime.go' }
    $ffmpegAsset = $Matches[1]
    if ($runtimeManager -notmatch '(?m)^\s*buildID\s*=\s*"([^"]+)"') { throw 'FFmpeg dated buildID missing in runtime.go' }
    $ffmpegBuildID = $Matches[1]
    if ($ffmpegAsset -cnotmatch '^MirrPane-ffmpeg-(N-\d+-g([0-9a-f]{7,40}))-(\d{8})-win64\.zip$') {
        throw "FFmpeg assetName has an unsupported format: $ffmpegAsset (expected MirrPane-ffmpeg-N-<build>-g<commit>-YYYYMMDD-win64.zip)"
    }
    $ffmpegBuild = "$($Matches[1])-$($Matches[3])"
    $ffmpegCommitPrefix = $Matches[2]
    $ffmpegBuildDate = $Matches[3]
    if ($ffmpegBuildID -cne $ffmpegBuild) {
        throw "FFmpeg buildID does not match assetName: $ffmpegBuildID versus $ffmpegAsset"
    }
    # The asset name abbreviates the FFmpeg commit; the workflow carries the
    # full source revision for the licence notice's corresponding-source link.
    $ffmpegWorkflow = Get-Content -LiteralPath (Join-Path $root '.github\workflows\ffmpeg-runtime.yml') -Raw
    if ($ffmpegWorkflow -notmatch '(?m)^\s*FFMPEG_COMMIT:\s*([0-9a-f]{40})\s*$') { throw 'FFMPEG_COMMIT missing in .github/workflows/ffmpeg-runtime.yml' }
    $ffmpegCommit = $Matches[1]
    if (-not $ffmpegCommit.StartsWith($ffmpegCommitPrefix)) {
        throw "FFmpeg workflow commit $ffmpegCommit does not match assetName commit $ffmpegCommitPrefix"
    }
    # The runtime release tag names the FFmpeg commit prefix and build date:
    # ffmpeg-runtime-<commit prefix>-YYYYMMDD.
    if ($ffmpegTag -cnotmatch '^ffmpeg-runtime-([0-9a-f]{7,40})-(\d{8})$') { throw "FFmpeg releaseTag has an unsupported format: $ffmpegTag" }
    $ffmpegTagCommit = $Matches[1]
    $ffmpegTagDate = $Matches[2]
    if (-not $ffmpegCommit.StartsWith($ffmpegTagCommit)) {
        throw "FFmpeg releaseTag commit $ffmpegTagCommit does not prefix assetName commit $ffmpegCommit"
    }
    try {
        $ffmpegTagDate = [datetime]::ParseExact($ffmpegTagDate, 'yyyyMMdd', [Globalization.CultureInfo]::InvariantCulture).ToString('yyyyMMdd', [Globalization.CultureInfo]::InvariantCulture)
    } catch {
        throw "FFmpeg releaseTag contains an invalid date: $ffmpegTag"
    }
    if ($ffmpegTagDate -cne $ffmpegBuildDate) {
        throw "FFmpeg releaseTag date $ffmpegTagDate does not match buildID date $ffmpegBuildDate"
    }
    $nativeNotice = if ($native.origin -eq 'prebuilt') {
@"
OBS plugin obs-plugin\MirrPaneOBS.dll: built from obs-plugin\src against the OBS Studio 31.0.3
libobs headers (GPL-2.0-or-later, see obs-plugin\include\obs and THIRD_PARTY_LICENSES.txt);
prebuilt archive $($native.asset) ($($native.tag), source commit $($native.sourceCommit)),
built by .github/workflows/native.yml.
Virtual camera virtual-camera\MirrPaneVirtualCamera.dll: built from virtual-camera\src and
obs-plugin\src\mirrpane_shm.c/.h (GPL-3.0, see LICENSE); same prebuilt archive.
"@
    } else {
@"
OBS plugin obs-plugin\MirrPaneOBS.dll: built locally from obs-plugin\src against the OBS Studio 31.0.3
libobs headers (GPL-2.0-or-later, see obs-plugin\include\obs and THIRD_PARTY_LICENSES.txt).
Virtual camera virtual-camera\MirrPaneVirtualCamera.dll: built locally from virtual-camera\src and
obs-plugin\src\mirrpane_shm.c/.h (GPL-3.0, see LICENSE).
"@
    }
    $sourceNotice = @"
MirrPane ${Version}: GNU GPL version 3; see LICENSE.
Application source: https://github.com/Miku0139oao/MirrPane
Go modules compiled into MirrPane.exe: see THIRD_PARTY_LICENSES.txt.
$($nativeNotice.TrimEnd())
FFmpeg shared runtime: $ffmpegBuildID; GNU LGPL version 2.1 or later; see COPYING.
Pinned binary asset: $ffmpegAsset
Pinned runtime release: https://github.com/Miku0139oao/MirrPane/releases/tag/$ffmpegTag
Pinned binary SHA256: $ffmpegDigest
FFmpeg corresponding source: https://github.com/FFmpeg/FFmpeg/tree/$ffmpegCommit
Build scripts and configuration (the complete scripts that produced this binary):
https://github.com/Miku0139oao/MirrPane/blob/v${Version}/scripts/ffmpeg-runtime/build.sh
https://github.com/Miku0139oao/MirrPane/blob/v${Version}/.github/workflows/ffmpeg-runtime.yml
Release distributors must provide the complete corresponding source for their conveyed build.
"@
    Set-Content -LiteralPath (Join-Path $stage 'SOURCE.txt') -Value $sourceNotice -Encoding utf8

    # --- readme --------------------------------------------------------------

    $ffmpegNote = if ($Lite) {
        "  （精簡版）本包不含 FFmpeg 執行檔；首次啟動會自動下載並以 SHA-256 驗證（約 2 MB），需要網路連線。"
    } else { '' }
    $readme = @"
鏡屏 MirrPane $Version — Windows x64 AirPlay 螢幕接收器

用法
  1. 解壓到可寫入的資料夾，執行 MirrPane.exe。
$ffmpegNote
  2. 將 Windows 電腦與 iPhone 或 iPad 連到同一個區域網路。
  3. 在 iPhone 或 iPad 開啟「控制中心」→「螢幕鏡像輸出」，選擇「鏡屏」。
  4. 首次連線時，在電腦上確認裝置名稱並按「允許連線」，再從手機或平板選取一次「鏡屏」。
  5. 使用 OBS：設定 → 錄影與 OBS → OBS 輸出按「安裝 OBS 外掛」（先關閉 OBS），重新啟動 OBS 後在來源新增
     「鏡屏 MirrPane（低延遲）」，畫面與聲音直接從共享記憶體讀取，延遲最低。
  6. 使用其他直播或視訊軟體（例如抖音直播伴侶）：設定 → 錄影與 OBS → 虛擬攝影機 → 按「安裝虛擬攝影機」，
     在應用程式的攝影機來源選擇「鏡屏 MirrPane」。虛擬攝影機只提供畫面，沒有聲音。

若 Windows 防火牆詢問權限，請允許接收器在私人網路通訊。

程式資料
  config\        裝置設定、配對金鑰與信任名單
  logs\          接收器日誌 airplayd.log
  screenshots\   儲存的截圖
  obs-plugin\    OBS 外掛 MirrPaneOBS.dll（免安裝版 OBS 請改放進 obs-plugins\64bit）
  virtual-camera\ 虛擬攝影機 MirrPaneVirtualCamera.dll（DirectShow，64 位元應用程式）
MyGo 的著色器快取位於 %LOCALAPPDATA%\MyGo\ShaderCache。

授權
  GPLv3。本程式包含 FFmpeg（LGPL 2.1 或更新版本，見 COPYING）與 MyGo（MIT）。
  第三方元件授權見 THIRD_PARTY_LICENSES.txt，來源與建置資訊見 SOURCE.txt。

正式版本、下載及 SHA-256 校驗檔
  https://github.com/Miku0139oao/MirrPane/releases
"@
    Set-Content -Path (Join-Path $stage 'README.txt') -Value $readme -Encoding utf8

    # --- stage the zip and checksum privately ---------------------------------

    $size = (Get-ChildItem $stage -Recurse -File | Measure-Object -Property Length -Sum).Sum / 1MB
    Write-Host ("staged {0:N0} MB in {1}" -f $size, $stage)

    # Build both outputs beside the staging tree. Nothing under dist\ is
    # replaced until every piece exists, so a failure here leaves the previous
    # complete output set untouched.
    $tempZip = Join-Path $stagingParent ("MirrPane-$Version-win64-{0}.zip" -f [guid]::NewGuid().ToString('N'))
    # Reproducible layout: sorted entries, fixed timestamps (see the function).
    New-ReproducibleZip $stage $tempZip
    $hash = (Get-FileHash -LiteralPath $tempZip -Algorithm SHA256).Hash.ToLowerInvariant()
    $zipSize = (Get-Item -LiteralPath $tempZip).Length / 1MB
    $tempSha = Join-Path $stagingParent ("MirrPane-$Version-win64-{0}.sha256" -f [guid]::NewGuid().ToString('N'))
    # LF (not Set-Content's CRLF) so sha256sum -c accepts the sidecar as-is.
    [IO.File]::WriteAllText($tempSha, "$hash  $(Split-Path -Leaf $zip)`n", [Text.ASCIIEncoding]::new())

    # --- publish one complete, verified output set ---------------------------

    # Re-check immediately before touching anything; a launched copy must
    # never be replaced under the running process.
    Assert-NoRunningInstall $finalDir

    # The archive is written from the clean staging tree, before any existing
    # install's user data is carried over into the unpacked folder.
    $hasUserData = $false
    if (Test-Path -LiteralPath $finalDir) {
        $hasUserData = Copy-UserContent $finalDir $stage
    }

    $oldDirMoved = $false
    $dirSwapped = $false
    $zipReplaced = $false
    $shaReplaced = $false
    $stageBackup = $null
    $zipBackup = $null
    $shaBackup = $null

    try {
        # Replace the archive and checksum first. A locked target (for example
        # an open .sha256) fails here, before the unpacked install is touched.
        if (Test-Path -LiteralPath $zip) {
            $zipBackup = Join-Path $stagingParent ("previous-zip-{0}-{1}" -f $Version, [guid]::NewGuid().ToString('N'))
            [IO.File]::Replace($tempZip, $zip, $zipBackup)
        }
        else {
            [IO.File]::Move($tempZip, $zip)
        }
        $tempZip = $null
        $zipReplaced = $true

        if (Test-Path -LiteralPath $shaFile) {
            $shaBackup = Join-Path $stagingParent ("previous-sha-{0}-{1}" -f $Version, [guid]::NewGuid().ToString('N'))
            [IO.File]::Replace($tempSha, $shaFile, $shaBackup)
        }
        else {
            [IO.File]::Move($tempSha, $shaFile)
        }
        $tempSha = $null
        $shaReplaced = $true

        # Swap the unpacked build last.
        if (Test-Path -LiteralPath $finalDir) {
            $stageBackup = Join-Path $stagingParent ("previous-{0}-{1}-{2}" -f $Version, (Get-Date -Format 'yyyyMMddHHmmss'), [guid]::NewGuid().ToString('N'))
            Move-Item -LiteralPath $finalDir -Destination $stageBackup
            $oldDirMoved = $true
        }
        Move-Item -LiteralPath $stage -Destination $finalDir
        $dirSwapped = $true

        # The visible set must belong to this one build.
        $actual = (Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash.ToLowerInvariant()
        $recorded = ((Get-Content -LiteralPath $shaFile -Raw).Trim() -split '\s+')[0]
        if ($actual -cne $hash -or $recorded -cne $hash) {
            throw 'published archive and checksum disagree'
        }
        $requiredPublished = @((Join-Path $finalDir 'MirrPane.exe'), (Join-Path $finalDir 'obs-plugin\MirrPaneOBS.dll'), (Join-Path $finalDir 'virtual-camera\MirrPaneVirtualCamera.dll'))
        if (-not $Lite) { $requiredPublished += (Join-Path $finalDir 'ffmpeg\avcodec-63.dll') }
        foreach ($required in $requiredPublished) {
            if (-not (Test-Path -LiteralPath $required -PathType Leaf)) { throw "published folder is incomplete: $required missing" }
        }
    }
    catch {
        # Restore the previous complete set in reverse order. Any partially
        # published piece is removed so the restore targets are free.
        $failure = $_
        $rollbackProblems = @()
        $folderRestored = $true
        try {
            if (($dirSwapped -or $oldDirMoved) -and (Test-Path -LiteralPath $finalDir)) {
                Remove-Item -LiteralPath $finalDir -Recurse -Force
            }
            if ($oldDirMoved -and (Test-Path -LiteralPath $stageBackup)) {
                Move-Item -LiteralPath $stageBackup -Destination $finalDir
            }
        }
        catch {
            # The unpacked folder could not be rolled back. Keep the new archive
            # and checksum rather than pairing them with an older folder.
            $folderRestored = $false
            $rollbackProblems += "install folder: $($_.Exception.Message); previous install: $stageBackup"
        }
        if ($folderRestored) {
            try {
                if ($shaReplaced) {
                    if (Test-Path -LiteralPath $shaFile) { Remove-Item -LiteralPath $shaFile -Force }
                    if ($shaBackup -and (Test-Path -LiteralPath $shaBackup)) { Move-Item -LiteralPath $shaBackup -Destination $shaFile }
                }
            }
            catch { $rollbackProblems += "checksum: $($_.Exception.Message); previous checksum: $shaBackup" }
            try {
                if ($zipReplaced) {
                    if (Test-Path -LiteralPath $zip) { Remove-Item -LiteralPath $zip -Force }
                    if ($zipBackup -and (Test-Path -LiteralPath $zipBackup)) { Move-Item -LiteralPath $zipBackup -Destination $zip }
                }
            }
            catch { $rollbackProblems += "archive: $($_.Exception.Message); previous archive: $zipBackup" }
        }
        $message = "packaging failed; the previous output set was restored: $($failure.Exception.Message)"
        if ($rollbackProblems.Count -gt 0) {
            $message = "packaging failed and restoring the previous output set was incomplete: $($failure.Exception.Message). $($rollbackProblems -join '; ')"
        }
        throw $message
    }

    # The new set is visible and verified. Discard the old pair; keep the old
    # install when it holds user data so nothing is lost.
    foreach ($old in @($zipBackup, $shaBackup)) {
        if ($old -and (Test-Path -LiteralPath $old)) {
            Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
        }
    }
    if ($stageBackup) {
        if ($hasUserData) {
            Write-Warning "kept the previous installation, including its user files, at $stageBackup"
        }
        else {
            try {
                Remove-Item -LiteralPath $stageBackup -Recurse -Force
            }
            catch {
                Write-Warning "could not remove the previous installation at $stageBackup ($($_.Exception.Message)); an app using the virtual camera (for example a streaming program) may still have its DLL loaded. Close it and delete that folder."
            }
        }
    }

    $published = $true
}
finally {
    # Dispose only this run's staging directory. A kept previous install lives
    # under the same parent and is intentionally left alone.
    if ($tempZip -and (Test-Path -LiteralPath $tempZip)) {
        Remove-Item -LiteralPath $tempZip -Force -ErrorAction SilentlyContinue
    }
    if ($tempSha -and (Test-Path -LiteralPath $tempSha)) {
        Remove-Item -LiteralPath $tempSha -Force -ErrorAction SilentlyContinue
    }
    if (-not $published -and (Test-Path -LiteralPath $stage)) {
        Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
    }
    if ((Test-Path -LiteralPath $stagingParent) -and -not (Get-ChildItem -LiteralPath $stagingParent -Force)) {
        Remove-Item -LiteralPath $stagingParent -Force
    }
    if ($packageLock) {
        $packageLock.Dispose()
        $packageLock = $null
    }
    if (Test-Path -LiteralPath $lockPath) {
        Remove-Item -LiteralPath $lockPath -Force -ErrorAction SilentlyContinue
    }
}

Write-Host ("wrote {0} ({1:N0} MB)" -f $zip, $zipSize)
Write-Host ("SHA256 {0}  {1}" -f $hash, (Split-Path -Leaf $zip))
Write-Host ("unpacked build ready at {0}" -f $finalDir)
