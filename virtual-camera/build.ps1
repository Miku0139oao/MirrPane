# Builds the MirrPane DirectShow virtual camera (build\MirrPaneVirtualCamera.dll)
# and runs its self-test. Nothing else is needed to build: the filter links
# only against the Windows SDK's DirectShow GUID library and system DLLs.
#
# Usage:  .\virtual-camera\build.ps1 [-SkipTest]
#
# Needs the MSVC x64 toolchain: Visual Studio 2022 Build Tools with the C++
# workload, or any Visual Studio with it installed.
param(
    [switch]$SkipTest
)

$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot
$repo = Split-Path $root -Parent
$build = Join-Path $root 'build'
$obj = Join-Path $build 'obj'
$testObj = Join-Path $build 'test'
$src = Join-Path $root 'src'
$shmSrc = Join-Path $repo 'obs-plugin\src'
$shmObj = Join-Path $build 'shm'

function Find-VcVars {
    $candidates = @()
    if ($env:VCINSTALLDIR) { $candidates += (Join-Path $env:VCINSTALLDIR 'Auxiliary\Build\vcvars64.bat') }
    $vswhere = Join-Path ${env:ProgramFiles(x86)} 'Microsoft Visual Studio\Installer\vswhere.exe'
    if (Test-Path -LiteralPath $vswhere) {
        $install = & $vswhere -latest -products * -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 -property installationPath 2>$null | Select-Object -First 1
        if ($install) { $candidates += (Join-Path $install 'VC\Auxiliary\Build\vcvars64.bat') }
    }
    foreach ($c in $candidates) {
        if (Test-Path -LiteralPath $c) { return $c }
    }
    throw 'vcvars64.bat not found: install Visual Studio 2022 Build Tools with the C++ workload'
}

# Import the MSVC environment into this process so cl/lib run directly.
$vcvars = Find-VcVars
$envLines = & cmd.exe /d /c "call `"$vcvars`" >nul 2>nul && set"
if ($LASTEXITCODE -ne 0) { throw "vcvars64.bat failed: $vcvars" }
foreach ($line in $envLines) {
    $i = $line.IndexOf('=')
    if ($i -gt 0) { Set-Item -Path ('env:' + $line.Substring(0, $i)) -Value $line.Substring($i + 1) }
}

New-Item -ItemType Directory -Force -Path $obj, $testObj, $shmObj | Out-Null
$dll = Join-Path $build 'MirrPaneVirtualCamera.dll'
$testExe = Join-Path $build 'test_vircam.exe'
$shmLib = @('strmiids.lib', 'ole32.lib', 'oleaut32.lib', 'advapi32.lib', 'winmm.lib', 'user32.lib')

Push-Location $build
try {
    # /Brepro drops source paths, timestamps and PDB GUIDs from the binaries, so
    # rebuilding the same sources yields identical DLLs (the prebuilt archive
    # fingerprint and the release build rely on reproducible outputs).
    & cl.exe /nologo /Brepro /c /O2 /W3 /std:c11 /MT /utf-8 /D_CRT_SECURE_NO_WARNINGS /I $shmSrc `
        (Join-Path $shmSrc 'mirrpane_shm.c') "/Fo:$shmObj\"
    if ($LASTEXITCODE -ne 0) { throw 'cl.exe failed to build mirrpane_shm.c' }

    & cl.exe /nologo /Brepro /LD /O2 /W3 /std:c++17 /MT /utf-8 /D_CRT_SECURE_NO_WARNINGS /I $src /I $shmSrc `
        (Join-Path $src 'mirrpane_vircam.cpp') (Join-Path $src 'vircam_format.cpp') `
        (Join-Path $shmObj 'mirrpane_shm.obj') `
        "/Fe:$dll" "/Fo:$obj\" `
        /link /Brepro "/DEF:$(Join-Path $src 'mirrpane_vircam.def')" @shmLib
    if ($LASTEXITCODE -ne 0) { throw 'cl.exe failed to build the virtual camera filter' }

    & cl.exe /nologo /Brepro /O2 /W3 /std:c++17 /MT /utf-8 /D_CRT_SECURE_NO_WARNINGS /DMIRRPANE_VIRCAM_NO_DLLMAIN /DMIRRPANE_ENABLE_TEST_HOOKS /I $src /I $shmSrc `
        (Join-Path $root 'test\test_vircam.cpp') (Join-Path $src 'mirrpane_vircam.cpp') (Join-Path $src 'vircam_format.cpp') `
        (Join-Path $shmObj 'mirrpane_shm.obj') @shmLib `
        "/Fe:$testExe" "/Fo:$testObj\" /link /Brepro
    if ($LASTEXITCODE -ne 0) { throw 'cl.exe failed to build the virtual camera self-test' }

    if (-not $SkipTest) {
        & $testExe
        if ($LASTEXITCODE -ne 0) { throw 'virtual camera self-test failed' }
    }
}
finally {
    Pop-Location
}

Write-Host "built $dll"
