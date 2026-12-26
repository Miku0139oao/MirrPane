# Builds the MirrPane OBS plugin (build\MirrPaneOBS.dll) and runs its C
# self-test. OBS Studio is not needed to build: the plugin links against an
# import library generated from src\mirrpane_obs.def and imports obs.dll when
# OBS loads it.
#
# Usage:  .\obs-plugin\build.ps1 [-SkipTest]
#
# Needs the MSVC x64 toolchain: Visual Studio 2022 Build Tools with the C++
# workload, or any Visual Studio with it installed.
param(
    [switch]$SkipTest
)

$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot
$build = Join-Path $root 'build'
$pluginObj = Join-Path $build 'plugin'
$testObj = Join-Path $build 'test'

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

New-Item -ItemType Directory -Force -Path $pluginObj, $testObj | Out-Null
$include = Join-Path $root 'include\obs'
$src = Join-Path $root 'src'
$obsLib = Join-Path $build 'obs.lib'
$dll = Join-Path $build 'MirrPaneOBS.dll'
$testExe = Join-Path $build 'test_shm.exe'

Push-Location $build
try {
    # /Brepro drops source paths, timestamps and PDB GUIDs from the binaries, so
    # rebuilding the same sources yields identical DLLs (the prebuilt archive
    # fingerprint and the release build rely on reproducible outputs).
    & lib.exe /nologo /Brepro "/def:$(Join-Path $src 'mirrpane_obs.def')" /machine:x64 "/out:$obsLib"
    if ($LASTEXITCODE -ne 0) { throw 'lib.exe failed to create the obs.dll import library' }

    & cl.exe /nologo /Brepro /LD /O2 /W3 /std:c11 /MT /utf-8 /D_CRT_SECURE_NO_WARNINGS /I $include /I $src `
        (Join-Path $src 'mirrpane_obs.c') (Join-Path $src 'mirrpane_shm.c') $obsLib `
        "/Fe:$dll" "/Fo:$pluginObj\" /link /Brepro
    if ($LASTEXITCODE -ne 0) { throw 'cl.exe failed to build the plugin' }

    & cl.exe /nologo /Brepro /O2 /W3 /std:c11 /MT /utf-8 /D_CRT_SECURE_NO_WARNINGS /I $src `
        (Join-Path $root 'test\test_shm.c') (Join-Path $src 'mirrpane_shm.c') `
        "/Fe:$testExe" "/Fo:$testObj\" /link /Brepro
    if ($LASTEXITCODE -ne 0) { throw 'cl.exe failed to build the self-test' }

    if (-not $SkipTest) {
        & $testExe
        if ($LASTEXITCODE -ne 0) { throw 'self-test failed' }
    }
}
finally {
    Pop-Location
}

Write-Host "built $dll"
