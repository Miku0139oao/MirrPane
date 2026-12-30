# End-to-end smoke test for the Windows installer (backend\cmd\mirrpane-setup
# and backend\cmd\mirrpane-unsetup, built by installer\build-installer.ps1).
#
# Builds isolated TEST installers from the same installer sources with a unique
# AppId, application name, startup value name and virtual-camera class ID baked
# in through -Define, then installs, upgrades and uninstalls them silently into
# a temporary folder. Only
# the test's own HKCU keys, Start Menu shortcut and temporary files are touched;
# no existing MirrPane installation, real virtual-camera registration, HKCU Run
# value, HKLM key or user data is read or modified, and no real MirrPane GUI is
# launched. The application executable installed for the close tests is a tiny
# event-waiting helper compiled on the fly with Add-Type, never the real app.
#
# Covered:
#   - silent install, payload files, Start Menu shortcut, uninstall entry
#   - install leaves an existing HKCU Run value untouched
#   - path-scoped update event (FNV-1a name) is signalled on install
#   - upgrade: current-build event-driven close, legacy-event close for an old
#     build, portable decoy at another path stays running, virtual camera DLL
#     moved aside while loaded by another process, user data preserved
#   - uninstall: running MirrPane at the install path closed, loaded virtual
#     camera DLL renamed aside without failing, silent uninstall keeps
#     settings/logs/screenshots/recordings, HKCU Run value and camera keys and
#     uninstall entry removed
#   - uninstall with /DELETEUSERDATA removes config/logs/screenshots and always
#     keeps recordings
#   - uninstall exits only when the uninstall runs is done and the original
#     unins000.exe cleans itself up afterwards
#   - /TASKS=desktopicon creates the desktop shortcut; upgrading a seeded Inno
#     Setup 0.10.13 layout (trailing-backslash InstallLocation, Inno Setup:*
#     and MajorVersion values, unins000.msg/.dat) installs into the recorded
#     folder, replaces the old values and removes both shortcuts on uninstall
#
# Usage:
#   .\scripts\test-installer.ps1 [-SourceDir <packaged folder>] [-Version 0.0.0-ci] [-KeepTemp]
#
# SourceDir defaults to dist\鏡屏-<Version> produced by package.ps1. In CI the
# job runs package.ps1 -Version 0.0.0-ci first and then calls this script.
# Exits 0 with a SKIP message when the packaged payload is missing.

param(
    [string]$Version = '0.0.0-ci',
    [string]$SourceDir = '',
    [switch]$KeepTemp
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$root = Split-Path -Parent $PSScriptRoot
$buildInstaller = Join-Path $root 'installer\build-installer.ps1'

$explicitSource = $PSBoundParameters.ContainsKey('SourceDir') -and -not [string]::IsNullOrWhiteSpace($SourceDir)
if ([string]::IsNullOrWhiteSpace($SourceDir)) { $SourceDir = Join-Path $root "dist\鏡屏-$Version" }
$SourceDir = [IO.Path]::GetFullPath($SourceDir)
foreach ($required in 'MirrPane.exe', 'ffmpeg\avcodec-63.dll', 'virtual-camera\MirrPaneVirtualCamera.dll') {
    if (-not (Test-Path -LiteralPath (Join-Path $SourceDir $required) -PathType Leaf)) {
        if ($explicitSource) { throw "packaged payload missing at ${SourceDir} ($required)" }
        Write-Host "SKIP: packaged payload missing at ${SourceDir} ($required); run package.ps1 -Version $Version first"
        exit 0
    }
}

$id = [guid]::NewGuid().ToString('N').Substring(0, 12)
$appGuid = [guid]::NewGuid().ToString().ToUpperInvariant()
$appIdDefine = "{$appGuid}"
$appName = "MirrPaneTest-$id"
$runValueName = "MirrPaneTest-$id"
$vcamClsid = [guid]::NewGuid().ToString().ToUpperInvariant()
$vcamInstanceClsid = '860BB310-5D01-11D0-BD3B-00A0C911CE86'
# Unique legacy-event name for the old-build fallback check, so the test never
# signals a real running MirrPane that listens on Local\MirrPane.UpdateQuit.
$legacyEventName = "Local\MirrPaneTest.UpdateQuit.$id"
$runKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
$runKeyExisted = Test-Path -LiteralPath $runKey
$uninstallRoot = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall'
$classesRoot = 'HKCU:\Software\Classes\CLSID'
$instanceParent = Join-Path $classesRoot "{$vcamInstanceClsid}\Instance"
$instanceParentExisted = Test-Path -LiteralPath $instanceParent
$testVcamKey = Join-Path $classesRoot "{$vcamClsid}"
$testInstanceKey = Join-Path $instanceParent "{$vcamClsid}"
$programsDir = [Environment]::GetFolderPath('Programs')
$shortcutPath = Join-Path $programsDir "$appName.lnk"
$desktopShortcut = Join-Path ([Environment]::GetFolderPath('DesktopDirectory')) "$appName.lnk"
$uninstallKey = Join-Path $uninstallRoot "{${appGuid}}_is1"

$passes = 0
$checks = [System.Collections.Generic.List[string]]::new()
function Assert-True([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw "ASSERT FAILED: $Message" }
    $script:passes++
    $script:checks.Add($Message)
    Write-Host "  ok: $Message"
}
function Assert-Equal([string]$Actual, [string]$Expected, [string]$Message) {
    Assert-True ($Actual -ceq $Expected) "$Message (got '$Actual', expected '$Expected')"
}
function Get-Sha256([string]$Path) {
    return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}
function Invoke-Exe {
    param([string]$FilePath, [string[]]$Arguments, [int]$TimeoutMs = 180000)
    $psi = [Diagnostics.ProcessStartInfo]::new()
    $psi.FileName = $FilePath
    $psi.UseShellExecute = $false
    foreach ($a in $Arguments) { $psi.ArgumentList.Add($a) }
    $p = [Diagnostics.Process]::Start($psi)
    try {
        if (-not $p.WaitForExit($TimeoutMs)) {
            try { $p.Kill() } catch { }
            throw "timed out after $TimeoutMs ms: $FilePath $($Arguments -join ' ')"
        }
        return $p.ExitCode
    }
    finally { $p.Dispose() }
}
function Wait-FileGone([string]$Path, [int]$TimeoutSeconds = 15) {
    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    while ((Test-Path -LiteralPath $Path) -and ([DateTime]::UtcNow -lt $deadline)) {
        Start-Sleep -Milliseconds 100
    }
    return -not (Test-Path -LiteralPath $Path)
}
function Wait-Until([scriptblock]$Condition, [int]$TimeoutSeconds = 15) {
    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    while (-not (& $Condition)) {
        if ([DateTime]::UtcNow -ge $deadline) { return $false }
        Start-Sleep -Milliseconds 100
    }
    return $true
}
function Wait-EventExists([string]$Name, [int]$TimeoutMs = 15000) {
    $deadline = [DateTime]::UtcNow.AddMilliseconds($TimeoutMs)
    do {
        try { return [System.Threading.EventWaitHandle]::OpenExisting($Name) }
        catch [System.Threading.WaitHandleCannotBeOpenedException] { Start-Sleep -Milliseconds 50 }
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "event $Name was not created in time"
}

# Path-scoped update event. Must mirror setup.UpdateQuitEventName (internal/setup) and
# the Go app: backslash-normalized directory, trailing backslash stripped (not
# the drive root), ASCII-only lowercasing, UTF-16LE bytes, FNV-1a 32-bit,
# lowercase 8 hex digits.
function Get-UpdateQuitEventName([string]$Directory) {
    $normalized = $Directory.Replace('/', '\')
    while (($normalized.Length -gt 3) -and $normalized.EndsWith('\')) { $normalized = $normalized.Substring(0, $normalized.Length - 1) }
    $lower = [Text.StringBuilder]::new()
    foreach ($ch in $normalized.ToCharArray()) {
        if (($ch -ge 'A') -and ($ch -le 'Z')) { [void]$lower.Append([char]([int]$ch + 32)) }
        else { [void]$lower.Append($ch) }
    }
    [uint64]$hash = 2166136261
    foreach ($b in [Text.Encoding]::Unicode.GetBytes($lower.ToString())) {
        $hash = (($hash -bxor [uint64]$b) * 16777619) -band 4294967295
    }
    return ('Local\MirrPane.UpdateQuit-{0:x8}' -f [uint32]$hash)
}

$tempRoot = Join-Path ([IO.Path]::GetTempPath()) "MirrPane-installer-test-$id"
$installDir = Join-Path $tempRoot 'app'
$outDir = Join-Path $tempRoot 'out'
$payloadV2 = Join-Path $tempRoot 'payload-v2'
$helperPath = Join-Path $tempRoot 'helper\MirrPane.exe'
$cleanupProcesses = [System.Collections.Generic.List[Diagnostics.Process]]::new()
$loadedLibraries = [System.Collections.Generic.List[IntPtr]]::new()
$installLog = Join-Path $tempRoot 'install.log'
$upgradeLog = Join-Path $tempRoot 'upgrade.log'
$uninstallLog = Join-Path $tempRoot 'uninstall.log'
$uninstallDeleteLog = Join-Path $tempRoot 'uninstall-delete.log'

function Load-NativeHelpers {
    Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class MirrPaneTestNative {
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    public static extern IntPtr LoadLibraryExW(string lpLibFileName, IntPtr hFile, uint dwFlags);
    [DllImport("kernel32.dll", SetLastError = true)]
    public static extern bool FreeLibrary(IntPtr hModule);
}
'@
}

function Load-LockedImage([string]$Path) {
    # DONT_RESOLVE_DLL_REFERENCES maps the PE image without running DllMain or
    # resolving imports. The loaded image cannot be deleted (like a DirectShow
    # filter loaded by Discord/OBS) but can be renamed, exactly the case the
    # installer handles. Returns IntPtr.Zero when the file is not a loadable PE.
    $handle = [MirrPaneTestNative]::LoadLibraryExW($Path, [IntPtr]::Zero, 0x1)
    if ($handle -ne [IntPtr]::Zero) { $script:loadedLibraries.Add($handle) }
    return $handle
}

function Release-LockedImage([IntPtr]$Handle) {
    if ($Handle -ne [IntPtr]::Zero) {
        [void][MirrPaneTestNative]::FreeLibrary($Handle)
        $idx = $script:loadedLibraries.IndexOf($Handle)
        if ($idx -ge 0) { $script:loadedLibraries.RemoveAt($idx) }
    }
}

function Start-EventWaiter([string]$ExePath, [string]$ReadyEventName, [string]$WaitEventName) {
    $psi = [Diagnostics.ProcessStartInfo]::new()
    $psi.FileName = $ExePath
    $psi.UseShellExecute = $false
    $psi.ArgumentList.Add($ReadyEventName)
    $psi.ArgumentList.Add($WaitEventName)
    $p = [Diagnostics.Process]::Start($psi)
    $script:cleanupProcesses.Add($p)
    $ready = Wait-EventExists $ReadyEventName
    try {
        if (-not $ready.WaitOne(10000)) { throw "helper did not become ready: $ExePath" }
    }
    finally { $ready.Dispose() }
    return $p
}

function Stop-TrackedProcess([Diagnostics.Process]$Process, [int]$ExitCodeExpected = -1) {
    if (-not $Process) { return }
    if (-not $Process.HasExited) {
        try { $Process.Kill() } catch { }
        try { [void]$Process.WaitForExit(5000) } catch { }
    }
    if ($ExitCodeExpected -ge 0) {
        Assert-True ($Process.HasExited) "process $($Process.Id) exited"
        if ($ExitCodeExpected -eq 0) {
            # ExitCode is only reliable if the process ended on its own; a
            # killed process reports a non-zero code on Windows.
            Assert-Equal ([string]$Process.ExitCode) '0' "process $($Process.Id) exited gracefully after the update event"
        }
    }
}

function Show-LogTail([string]$Path) {
    if (Test-Path -LiteralPath $Path -PathType Leaf) {
        Write-Host "--- $Path (tail) ---"
        Get-Content -LiteralPath $Path -Tail 25 | ForEach-Object { Write-Host "  $_" }
    }
}

try {
    New-Item -ItemType Directory -Force -Path $tempRoot, $outDir, (Split-Path -Parent $helperPath) | Out-Null
    Load-NativeHelpers

    # Compile the tiny test executable with the .NET Framework C# compiler that
    # ships with Windows. It creates/opens a named event, signals a ready
    # event, then waits for the update event and exits with code 0.
    $csc = Join-Path $env:WINDIR 'Microsoft.NET\Framework64\v4.0.30319\csc.exe'
    if (-not (Test-Path -LiteralPath $csc -PathType Leaf)) {
        throw "C# compiler not found at $csc (needed to build the event-waiter test helper)"
    }
    $helperSource = Join-Path (Split-Path -Parent $helperPath) 'helper.cs'
    $helperCode = @'
using System;
using System.Threading;
static class Program {
    static int Main(string[] args) {
        if (args.Length < 2) return 2;
        using (var wait = new EventWaitHandle(false, EventResetMode.ManualReset, args[1]))
        using (var ready = new EventWaitHandle(false, EventResetMode.ManualReset, args[0])) {
            ready.Set();
            return wait.WaitOne(60000) ? 0 : 3;
        }
    }
}
'@
    Set-Content -LiteralPath $helperSource -Value $helperCode -Encoding ascii
    & $csc /nologo /target:winexe /optimize+ "/out:$helperPath" $helperSource
    if ($LASTEXITCODE -ne 0 -or -not (Test-Path -LiteralPath $helperPath -PathType Leaf)) {
        throw "csc.exe failed to build the test helper ($LASTEXITCODE)"
    }

    # Build the isolated test installer from the real installer sources with
    # unique identity values. Two builds: v1 (SourceDir) and v2 (copy with a
    # changed virtual camera DLL so the upgrade is observable).
    $commonDefines = @(
        "AppId=$appIdDefine"
        "AppName=$appName"
        "RunValueName=$runValueName"
        "VcamClsid=$vcamClsid"
        "VcamInstanceClsid=$vcamInstanceClsid"
        "LegacyUpdateQuitEvent=$legacyEventName"
        'TestInstaller=1'
    )
    $v1Base = "MirrPane-test-$id-setup"
    $v2Base = "MirrPane-test-$id-v2-setup"
    Write-Host 'building isolated test installers'
    & $buildInstaller -Version $Version -SourceDir $SourceDir -OutputDir $outDir -OutputBaseFilename $v1Base -Define $commonDefines
    Copy-Item -LiteralPath $SourceDir -Destination $payloadV2 -Recurse -Force
    $vcamV1 = Join-Path $SourceDir 'virtual-camera\MirrPaneVirtualCamera.dll'
    $vcamV2 = Join-Path $payloadV2 'virtual-camera\MirrPaneVirtualCamera.dll'
    $vcamV1Hash = Get-Sha256 $vcamV1
    # Appending bytes keeps the PE valid (and loadable as an image) while
    # changing the file digest.
    [IO.File]::AppendAllText($vcamV2, "`nMirrPane installer test v2`n", [Text.Encoding]::ASCII)
    $vcamV2Hash = Get-Sha256 $vcamV2
    Assert-True ($vcamV1Hash -cne $vcamV2Hash) 'v2 payload has a different virtual camera DLL'
    & $buildInstaller -Version $Version -SourceDir $payloadV2 -OutputDir $outDir -OutputBaseFilename $v2Base -Define $commonDefines
    $setupV1 = Join-Path $outDir "$v1Base.exe"
    $setupV2 = Join-Path $outDir "$v2Base.exe"

    # --- seed user state that install must not modify -------------------------
    $runSentinel = '"C:\sentinel\MirrPane.exe" --autostart'
    if (-not (Test-Path -LiteralPath $runKey)) { New-Item -Path $runKey -Force | Out-Null }
    New-ItemProperty -Path $runKey -Name $runValueName -Value $runSentinel -PropertyType String -Force | Out-Null
    New-Item -Force -Path (Join-Path $testVcamKey 'InprocServer32') | Out-Null
    Set-ItemProperty -Path (Join-Path $testVcamKey 'InprocServer32') -Name '(default)' -Value (Join-Path $installDir 'virtual-camera\MirrPaneVirtualCamera.dll')
    New-Item -Force -Path $testInstanceKey | Out-Null

    $scopedEventV1 = Get-UpdateQuitEventName $installDir
    $phase1Scoped = [System.Threading.EventWaitHandle]::new($false, [System.Threading.EventResetMode]::ManualReset, $scopedEventV1)
    $phase1Legacy = [System.Threading.EventWaitHandle]::new($false, [System.Threading.EventResetMode]::ManualReset, $legacyEventName)

    # --- 1. fresh silent install ------------------------------------------------
    Write-Host 'installing test build silently'
    $code = Invoke-Exe $setupV1 @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=$installDir", "/LOG=$installLog")
    Assert-Equal ([string]$code) '0' 'silent install exit code'
    Assert-True (Test-Path -LiteralPath (Join-Path $installDir 'MirrPane.exe') -PathType Leaf) 'MirrPane.exe installed'
    Assert-Equal (Get-Sha256 (Join-Path $installDir 'MirrPane.exe')) (Get-Sha256 (Join-Path $SourceDir 'MirrPane.exe')) 'installed MirrPane.exe matches payload'
    Assert-Equal (Get-Sha256 (Join-Path $installDir 'virtual-camera\MirrPaneVirtualCamera.dll')) $vcamV1Hash 'installed virtual camera DLL matches payload'
    Assert-True (Test-Path -LiteralPath (Join-Path $installDir 'ffmpeg\avcodec-63.dll') -PathType Leaf) 'FFmpeg payload staged'
    Assert-True (Test-Path -LiteralPath $shortcutPath -PathType Leaf) 'Start Menu shortcut created'
    $regKey = @(Get-ChildItem -LiteralPath $uninstallRoot -ErrorAction SilentlyContinue | Where-Object { $_.PSChildName -like "{${appGuid}}_is1" })
    Assert-True ($regKey.Count -eq 1) 'HKCU uninstall entry created'
    $item = Get-ItemProperty -LiteralPath $runKey -Name $runValueName
    Assert-Equal ([string]$item.$runValueName) $runSentinel 'existing HKCU Run value preserved by install'
    Assert-True (Test-Path -LiteralPath $testVcamKey) 'existing HKCU virtual camera key preserved by install'
    Assert-True ($phase1Scoped.WaitOne(0)) 'path-scoped update event signalled on install'
    Assert-True (-not $phase1Legacy.WaitOne(0)) 'legacy update event not signalled when no matching process runs'
    $phase1Scoped.Dispose(); $phase1Scoped = $null
    $phase1Legacy.Dispose(); $phase1Legacy = $null

    # Marker user data that upgrades and default uninstall must preserve.
    $configMarker = Join-Path $installDir 'config\config.json'
    $logsMarker = Join-Path $installDir 'logs\airplayd.log'
    $shotsMarker = Join-Path $installDir 'screenshots\shot-1.png'
    $recordingsMarker = Join-Path $installDir 'recordings\capture-1.mp4'
    $unknownMarker = Join-Path $installDir 'custom-user-file.txt'
    New-Item -ItemType Directory -Force -Path (Split-Path -Parent $configMarker), (Split-Path -Parent $logsMarker), (Split-Path -Parent $shotsMarker), (Split-Path -Parent $recordingsMarker) | Out-Null
    [IO.File]::WriteAllText($configMarker, '{"device":"keep-me"}', [Text.UTF8Encoding]::new($false))
    Set-Content -LiteralPath $logsMarker -Value 'log line' -Encoding utf8
    Set-Content -LiteralPath $shotsMarker -Value 'png' -Encoding ascii
    Set-Content -LiteralPath $recordingsMarker -Value 'mp4' -Encoding ascii
    Set-Content -LiteralPath $unknownMarker -Value 'user' -Encoding utf8

    # --- 2. upgrade: current build closed via scoped event, decoy untouched, ----
    #        dll moved aside, old-build legacy event, data preserved ------------
    $vcamLockedV1 = Load-LockedImage (Join-Path $installDir 'virtual-camera\MirrPaneVirtualCamera.dll')
    $lockSimulated = $vcamLockedV1 -ne [IntPtr]::Zero
    if (-not $lockSimulated) { Write-Host 'note: virtual camera payload is not a loadable PE image; skipping the locked-DLL rename check' }

    # Current build: waits on the scoped event of THIS install directory.
    Copy-Item -LiteralPath $helperPath -Destination (Join-Path $installDir 'MirrPane.exe') -Force
    $ready1 = "Local\MirrPaneTest.Ready.$id.a"
    $running = Start-EventWaiter (Join-Path $installDir 'MirrPane.exe') $ready1 $scopedEventV1
    # Portable decoy at another path: must never be signalled or killed.
    $decoyDir = Join-Path $tempRoot 'portable'
    New-Item -ItemType Directory -Force -Path $decoyDir | Out-Null
    Copy-Item -LiteralPath $helperPath -Destination (Join-Path $decoyDir 'MirrPane.exe') -Force
    $decoyScoped = Get-UpdateQuitEventName $decoyDir
    $decoy = Start-EventWaiter (Join-Path $decoyDir 'MirrPane.exe') "Local\MirrPaneTest.Ready.$id.decoy" $decoyScoped
    # An old-style portable listening on the legacy event must not be signalled
    # when the target process answered the scoped event.
    $legacyDecoy = Start-EventWaiter (Join-Path $decoyDir 'MirrPane.exe') "Local\MirrPaneTest.Ready.$id.legacydecoy" $legacyEventName
    Start-Sleep -Milliseconds 200

    Write-Host 'upgrading with the current-build helper running'
    $code = Invoke-Exe $setupV2 @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=$installDir", "/LOG=$upgradeLog")
    Assert-Equal ([string]$code) '0' 'silent upgrade exit code'
    Stop-TrackedProcess $running 0
    Assert-True (-not $decoy.HasExited) 'portable MirrPane at another path left running'
    Assert-True (-not $legacyDecoy.HasExited) 'legacy-event listener not signalled when the target answered the scoped event'
    Assert-Equal (Get-Sha256 (Join-Path $installDir 'virtual-camera\MirrPaneVirtualCamera.dll')) $vcamV2Hash 'upgrade replaced the live virtual camera DLL'
    $oldImages = @(Get-ChildItem -LiteralPath (Join-Path $installDir 'virtual-camera') -Filter 'MirrPaneVirtualCamera.dll.old-*' -ErrorAction SilentlyContinue)
    if ($lockSimulated) {
        Assert-True ($oldImages.Count -eq 1) 'loaded previous virtual camera DLL kept as .old-*'
        Assert-Equal (Get-Sha256 $oldImages[0].FullName) $vcamV1Hash 'kept .old-* image is the previous DLL'
        Release-LockedImage $vcamLockedV1
        $vcamLockedV1 = [IntPtr]::Zero
        # Old image becomes deletable once the loader exits; leave the file in
        # place for the uninstaller to clean.
    } else {
        Assert-True ($oldImages.Count -eq 0) 'unlocked previous virtual camera DLL removed after upgrade'
    }
    Assert-Equal (Get-Sha256 (Join-Path $installDir 'MirrPane.exe')) (Get-Sha256 (Join-Path $SourceDir 'MirrPane.exe')) 'upgrade restored the payload executable'
    Assert-Equal ([string](Get-Content -LiteralPath $configMarker -Raw)) '{"device":"keep-me"}' 'upgrade preserved config'
    Assert-True (Test-Path -LiteralPath $logsMarker) 'upgrade preserved logs'
    Assert-True (Test-Path -LiteralPath $shotsMarker) 'upgrade preserved screenshots'
    Assert-True (Test-Path -LiteralPath $recordingsMarker) 'upgrade preserved recordings'
    Assert-True (Test-Path -LiteralPath $unknownMarker) 'upgrade preserved unknown user files'
    Assert-Equal ([string](Get-ItemProperty -LiteralPath $runKey -Name $runValueName).$runValueName) $runSentinel 'upgrade preserved HKCU Run value'

    # --- 3. upgrade again with an OLD build listening only to the legacy event --
    Copy-Item -LiteralPath $helperPath -Destination (Join-Path $installDir 'MirrPane.exe') -Force
    $oldBuild = Start-EventWaiter (Join-Path $installDir 'MirrPane.exe') "Local\MirrPaneTest.Ready.$id.old" $legacyEventName
    Start-Sleep -Milliseconds 200
    Write-Host 'reinstalling with an old-build helper listening on the legacy event'
    $code = Invoke-Exe $setupV2 @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=$installDir", "/LOG=$upgradeLog")
    Assert-Equal ([string]$code) '0' 'silent reinstall over old-build helper exit code'
    Stop-TrackedProcess $oldBuild 0
    Assert-True (-not $decoy.HasExited) 'portable decoy still running after old-build fallback'
    # The legacy fallback is only sent when a process of this install is
    # running without a scoped event, so the legacy listener on the decoy is
    # expected to have exited; the path-scoped decoy above stays alive.
    Stop-TrackedProcess $legacyDecoy

    # --- 4. uninstall: running process closed, loaded DLL moved aside, data kept -
    $helperInstalled = Join-Path $installDir 'MirrPane.exe'
    Copy-Item -LiteralPath $helperPath -Destination $helperInstalled -Force
    $uninstallHelper = Start-EventWaiter $helperInstalled "Local\MirrPaneTest.Ready.$id.uninstall" (Get-UpdateQuitEventName $installDir)
    $vcamLockedV2 = Load-LockedImage (Join-Path $installDir 'virtual-camera\MirrPaneVirtualCamera.dll')
    $uninstallLocked = $vcamLockedV2 -ne [IntPtr]::Zero
    $unins = Join-Path $installDir 'unins000.exe'
    Assert-True (Test-Path -LiteralPath $unins -PathType Leaf) 'uninstaller present'

    Write-Host 'uninstalling silently (default: keep settings)'
    $code = Invoke-Exe $unins @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/LOG=$uninstallLog")
    Assert-Equal ([string]$code) '0' 'silent uninstall exit code'
    # The original unins000.exe copies itself to %TEMP%, waits for the copy to
    # finish and exits with its code; a delayed helper removes the renamed
    # original. The exit code above is therefore the real uninstall result,
    # and the entry is already gone; the waits cover the delayed file deletion.
    Assert-True (Wait-FileGone $unins 20) 'uninstall removed unins000.exe'
    Assert-True (Wait-Until { -not (Test-Path -LiteralPath $uninstallKey) } 20) 'uninstall removed the HKCU uninstall entry'
    Assert-True (Wait-Until { @(Get-ChildItem -LiteralPath $installDir -Filter 'unins000.exe.old-delete-*' -ErrorAction SilentlyContinue).Count -eq 0 } 15) 'uninstaller removed its renamed original'
    Stop-TrackedProcess $uninstallHelper 0
    Assert-True (Wait-FileGone $helperInstalled 20) 'uninstall removed MirrPane.exe after closing it'
    Assert-True (-not (Test-Path -LiteralPath (Join-Path $installDir 'virtual-camera\MirrPaneVirtualCamera.dll'))) 'uninstall freed the live virtual camera DLL path'
    if ($uninstallLocked) {
        $leftovers = @(Get-ChildItem -LiteralPath (Join-Path $installDir 'virtual-camera') -ErrorAction SilentlyContinue)
        Write-Host "  note: files left under virtual-camera after locked-DLL uninstall: $(($leftovers | ForEach-Object Name) -join ', ')"
        Assert-True (@($leftovers | Where-Object { $_.Name -notlike 'MirrPaneVirtualCamera.dll.old-uninstall-*' }).Count -eq 0) 'locked-DLL uninstall left only the moved-aside uninstall image'
    }
    Release-LockedImage $vcamLockedV2
    $vcamLockedV2 = [IntPtr]::Zero
    # The moved-aside image was only locked by this test process; once the
    # loader is gone, remove it so the second install starts from a clean
    # virtual-camera folder (a real user would keep it until apps restart).
    $vcamDir = Join-Path $installDir 'virtual-camera'
    if (Test-Path -LiteralPath $vcamDir) { Remove-Item -LiteralPath $vcamDir -Recurse -Force }
    Assert-True (Test-Path -LiteralPath $configMarker) 'default uninstall kept config'
    Assert-True (Test-Path -LiteralPath $logsMarker) 'default uninstall kept logs'
    Assert-True (Test-Path -LiteralPath $shotsMarker) 'default uninstall kept screenshots'
    Assert-True (Test-Path -LiteralPath $recordingsMarker) 'default uninstall kept recordings'
    Assert-True (Test-Path -LiteralPath $unknownMarker) 'default uninstall kept unknown user files'
    Assert-True (-not (Test-Path -LiteralPath $shortcutPath)) 'uninstall removed the Start Menu shortcut'
    Assert-True (-not (Test-Path -LiteralPath $testVcamKey)) 'uninstall removed the HKCU virtual camera class key'
    Assert-True (-not (Test-Path -LiteralPath $testInstanceKey)) 'uninstall removed the HKCU virtual camera instance key'
    $runAfter = Get-ItemProperty -LiteralPath $runKey -ErrorAction SilentlyContinue
    Assert-True (-not ($runAfter.PSObject.Properties.Name -contains $runValueName)) 'uninstall removed the HKCU Run value'
    Stop-TrackedProcess $decoy

    # --- 5. reinstall (keeps user data), then /DELETEUSERDATA uninstall ---------
    Write-Host 'reinstalling and uninstalling with /DELETEUSERDATA'
    $code = Invoke-Exe $setupV1 @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=$installDir", "/LOG=$installLog")
    Assert-Equal ([string]$code) '0' 'second silent install exit code'
    Assert-True (Test-Path -LiteralPath $configMarker) 'second install kept existing config'
    Assert-True (Test-Path -LiteralPath $recordingsMarker) 'second install kept existing recordings'
    Set-Content -LiteralPath $logsMarker -Value 'log line 2' -Encoding utf8
    New-Item -ItemType Directory -Force -Path (Split-Path -Parent $shotsMarker) | Out-Null
    Set-Content -LiteralPath $shotsMarker -Value 'png2' -Encoding ascii
    # A failed uninstall inside %TEMP% must keep the original unins000.exe
    # (not trigger the temp-copy self-delete timer) and the ARP entry.
    $lockedExe = [IO.File]::Open((Join-Path $installDir 'MirrPane.exe'), [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::None)
    try {
        $failCode = Invoke-Exe (Join-Path $installDir 'unins000.exe') @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', '/DELETEUSERDATA', "/LOG=$uninstallDeleteLog")
        Assert-Equal ([string]$failCode) '1' 'locked-exe uninstall exit code'
        Start-Sleep -Seconds 4
        Assert-True (Test-Path -LiteralPath (Join-Path $installDir 'unins000.exe') -PathType Leaf) 'failed uninstall under %TEMP% kept unins000.exe'
        Assert-True (Test-Path -LiteralPath $uninstallKey) 'failed uninstall kept the HKCU uninstall entry'
        Assert-True (Test-Path -LiteralPath $configMarker) 'failed /DELETEUSERDATA uninstall kept config'
    }
    finally {
        $lockedExe.Dispose()
    }
    # Reinstall to restore any program files removed before the locked exe failed.
    $code = Invoke-Exe $setupV1 @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=$installDir", "/LOG=$installLog")
    Assert-Equal ([string]$code) '0' 'reinstall after locked-exe uninstall exit code'
    $code = Invoke-Exe (Join-Path $installDir 'unins000.exe') @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', '/DELETEUSERDATA', "/LOG=$uninstallDeleteLog")
    Assert-Equal ([string]$code) '0' '/DELETEUSERDATA silent uninstall exit code'
    Assert-True (Wait-FileGone (Join-Path $installDir 'unins000.exe') 20) '/DELETEUSERDATA uninstall removed unins000.exe'
    Assert-True (Wait-Until { -not (Test-Path -LiteralPath $uninstallKey) } 20) '/DELETEUSERDATA uninstall removed the HKCU uninstall entry'
    Assert-True (Wait-FileGone (Join-Path $installDir 'MirrPane.exe') 20) '/DELETEUSERDATA uninstall removed program files'
    Assert-True (-not (Test-Path -LiteralPath (Join-Path $installDir 'config'))) '/DELETEUSERDATA removed config'
    Assert-True (-not (Test-Path -LiteralPath (Join-Path $installDir 'logs'))) '/DELETEUSERDATA removed logs'
    Assert-True (-not (Test-Path -LiteralPath (Join-Path $installDir 'screenshots'))) '/DELETEUSERDATA removed screenshots'
    Assert-True (Test-Path -LiteralPath $recordingsMarker) '/DELETEUSERDATA kept recordings'
    Assert-True (Test-Path -LiteralPath $unknownMarker) '/DELETEUSERDATA kept unknown user files'
    Assert-True (-not (Test-Path -LiteralPath (Join-Path $installDir 'virtual-camera'))) 'uninstall removed the virtual-camera folder when nothing was locked'

    # --- 6. /TASKS=desktopicon and upgrading a seeded Inno Setup 0.10.13 layout -
    # The seeded ARP entry is the shape the previous Inno Setup installer wrote:
    # the same {AppId}_is1 key, InstallLocation with a trailing backslash, the
    # "Inno Setup: *" strings and the four unprefixed version DWORDs, plus the
    # old unins000.msg and binary unins000.dat. Without /DIR the installer must
    # reuse that folder (UsePreviousAppDir), replace the old files, record the
    # desktopicon task and drop every Inno value.
    $innoDir = Join-Path $tempRoot 'inno-app'
    $innoLog = Join-Path $tempRoot 'inno-upgrade.log'
    New-Item -ItemType Directory -Force -Path $innoDir | Out-Null
    Set-Content -LiteralPath (Join-Path $innoDir 'unins000.msg') -Value 'old msg' -Encoding ascii
    Set-Content -LiteralPath (Join-Path $innoDir 'unins000.dat') -Value 'old binary uninstall data' -Encoding ascii
    Set-Content -LiteralPath (Join-Path $innoDir 'unins000.exe') -Value 'old inno uninstaller' -Encoding ascii
    Set-Content -LiteralPath (Join-Path $innoDir 'MirrPane.exe') -Value 'old exe' -Encoding ascii
    New-Item -Force -Path $uninstallKey | Out-Null
    $innoValues = @{
        'Inno Setup: Setup Version'  = '6.7.3'
        'Inno Setup: Selected Tasks' = 'desktopicon'
        'Inno Setup: App Path'       = ($innoDir + '\')
        'InstallLocation'            = ($innoDir + '\')
        'DisplayName'                = 'old display name'
    }
    foreach ($name in $innoValues.Keys) {
        New-ItemProperty -LiteralPath $uninstallKey -Name $name -Value $innoValues[$name] -PropertyType String -Force | Out-Null
    }
    foreach ($dword in 'MajorVersion', 'MinorVersion', 'VersionMajor', 'VersionMinor') {
        New-ItemProperty -LiteralPath $uninstallKey -Name $dword -Value 6 -PropertyType DWord -Force | Out-Null
    }
    Write-Host 'upgrading a seeded Inno Setup layout with /TASKS=desktopicon'
    $code = Invoke-Exe $setupV1 @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', '/TASKS=desktopicon', "/LOG=$innoLog")
    Assert-Equal ([string]$code) '0' 'Inno-layout upgrade exit code'
    Assert-Equal (Get-Sha256 (Join-Path $innoDir 'MirrPane.exe')) (Get-Sha256 (Join-Path $SourceDir 'MirrPane.exe')) 'Inno-layout upgrade installed into the recorded folder'
    Assert-True (-not (Test-Path -LiteralPath (Join-Path $innoDir 'unins000.msg'))) 'Inno-layout upgrade removed unins000.msg'
    $manifestText = Get-Content -LiteralPath (Join-Path $innoDir 'unins000.dat') -Raw
    Assert-True ($manifestText -match '"desktopicon"') 'Inno-layout upgrade recorded the desktopicon task'
    $arp = Get-ItemProperty -LiteralPath $uninstallKey
    $arpNames = @($arp.PSObject.Properties.Name)
    Assert-Equal ([string]$arp.InstallLocation) $innoDir 'Inno-layout upgrade rewrote InstallLocation without a trailing backslash'
    Assert-Equal ([string]$arp.DisplayName) $appName 'Inno-layout upgrade rewrote DisplayName'
    $leftoverInno = @($arpNames | Where-Object { $_ -like 'Inno Setup:*' -or $_ -in 'MajorVersion', 'MinorVersion', 'VersionMajor', 'VersionMinor' })
    Assert-True ($leftoverInno.Count -eq 0) "Inno-layout upgrade removed the Inno values (left: $($leftoverInno -join ', '))"
    Assert-True (Test-Path -LiteralPath $desktopShortcut -PathType Leaf) '/TASKS=desktopicon created the desktop shortcut'
    $code = Invoke-Exe (Join-Path $innoDir 'unins000.exe') @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/LOG=$uninstallDeleteLog")
    Assert-Equal ([string]$code) '0' 'Inno-layout uninstall exit code'
    Assert-True (Wait-Until { -not (Test-Path -LiteralPath $uninstallKey) } 20) 'Inno-layout uninstall removed the HKCU uninstall entry'
    Assert-True (-not (Test-Path -LiteralPath $desktopShortcut)) 'Inno-layout uninstall removed the desktop shortcut it created'
    Assert-True (-not (Test-Path -LiteralPath $shortcutPath)) 'Inno-layout uninstall removed the Start Menu shortcut'
    Assert-True (Wait-Until { -not (Test-Path -LiteralPath $innoDir) } 20) 'Inno-layout uninstall removed the empty install folder'

    Write-Host ''
    Write-Host "installer smoke test passed ($passes checks)"
}
catch {
    Write-Host "installer smoke test FAILED: $($_.Exception.Message)"
    Show-LogTail $installLog
    Show-LogTail $upgradeLog
    Show-LogTail $uninstallLog
    Show-LogTail $uninstallDeleteLog
    throw
}
finally {
    foreach ($proc in @($cleanupProcesses)) {
        if ($proc -and -not $proc.HasExited) { try { $proc.Kill() } catch { }; try { [void]$proc.WaitForExit(5000) } catch { } }
        if ($proc) { $proc.Dispose() }
    }
    foreach ($h in @($loadedLibraries)) { try { [void][MirrPaneTestNative]::FreeLibrary($h) } catch { } }

    # Remove only this test's own registry state (unique names/IDs).
    try {
        if (Test-Path -LiteralPath $runKey) {
            $runProps = Get-ItemProperty -LiteralPath $runKey -ErrorAction SilentlyContinue
            if ($runProps -and ($runProps.PSObject.Properties.Name -contains $runValueName)) {
                Remove-ItemProperty -LiteralPath $runKey -Name $runValueName -ErrorAction SilentlyContinue
            }
        }
        if (-not $runKeyExisted -and (Test-Path -LiteralPath $runKey)) {
            $runKeyItem = Get-Item -LiteralPath $runKey -ErrorAction SilentlyContinue
            if ($runKeyItem -and $runKeyItem.ValueCount -eq 0 -and $runKeyItem.SubKeyCount -eq 0) {
                Remove-Item -LiteralPath $runKey -Force -ErrorAction SilentlyContinue
            }
        }
    } catch { Write-Warning "cleanup: HKCU Run value: $($_.Exception.Message)" }
    try {
        if (Test-Path -LiteralPath $testVcamKey) { Remove-Item -LiteralPath $testVcamKey -Recurse -Force -ErrorAction SilentlyContinue }
        if (Test-Path -LiteralPath $testInstanceKey) { Remove-Item -LiteralPath $testInstanceKey -Recurse -Force -ErrorAction SilentlyContinue }
        if (-not $instanceParentExisted -and (Test-Path -LiteralPath $instanceParent)) { Remove-Item -LiteralPath $instanceParent -Force -ErrorAction SilentlyContinue }
    } catch { Write-Warning "cleanup: HKCU virtual camera keys: $($_.Exception.Message)" }
    try {
        foreach ($key in @($uninstallKey)) {
            if (Test-Path -LiteralPath $key) { Remove-Item -LiteralPath $key -Recurse -Force -ErrorAction SilentlyContinue }
        }
        foreach ($child in @(Get-ChildItem -LiteralPath $uninstallRoot -ErrorAction SilentlyContinue)) {
            $props = Get-ItemProperty -LiteralPath $child.PSPath -ErrorAction SilentlyContinue
            if ($props -and $props.DisplayName -ceq $appName) {
                Remove-Item -LiteralPath $child.PSPath -Recurse -Force -ErrorAction SilentlyContinue
            }
        }
    } catch { Write-Warning "cleanup: HKCU uninstall entry: $($_.Exception.Message)" }
    foreach ($shortcut in @($shortcutPath, $desktopShortcut)) {
        try { if (Test-Path -LiteralPath $shortcut) { Remove-Item -LiteralPath $shortcut -Force -ErrorAction SilentlyContinue } } catch { }
    }
    if ($KeepTemp) {
        Write-Host "kept test folder: $tempRoot"
    } else {
        for ($attempt = 1; $attempt -le 10 -and (Test-Path -LiteralPath $tempRoot); $attempt++) {
            try { Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction Stop }
            catch { Start-Sleep -Milliseconds 300 }
        }
        if (Test-Path -LiteralPath $tempRoot) { Write-Warning "could not remove test folder $tempRoot" }
    }
}
