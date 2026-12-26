# Runs the repository's Go benchmarks and writes a Markdown report plus JSON.
#
# The script records the machine and toolchain (OS, CPU, memory, GPU, Go
# version, git commit and working-tree state), runs `go test -bench` with
# -benchmem -count 5 (configurable) and `-json`, and writes:
#   <OutputDir>\benchmark-<timestamp>.md        human-readable median table
#   <OutputDir>\benchmark-<timestamp>.json      structured results + all samples
#   <OutputDir>\benchmark-<timestamp>.raw.jsonl raw `go test -json` event stream
#
# Default output is dist\benchmarks (gitignored, like other build outputs).
# These are single-machine numbers: use them to compare commits on the same
# PC, not as cross-machine absolutes.
#
# Usage:
#   .\scripts\run-benchmarks.ps1 [-Count 5] [-Bench <regex>] [-Packages <list>]
#                                [-OutputDir <dir>] [-Benchtime <d>]
#                                [-FfmpegDir <dir>] [-Timeout 30m]
#
# The FFmpeg runtime (needed by the decode benchmarks) is taken from
# -FfmpegDir, MIRRPANE_FFMPEG_DIR, or fetched/verified via
# scripts\fetch-ffmpeg.ps1 -Pinned when none is configured.

param(
    [string]$Bench = '.',
    [int]$Count = 5,
    [string]$Packages = '',
    [string]$OutputDir = '',
    [string]$Benchtime = '',
    [string]$FfmpegDir = '',
    [string]$Timeout = '30m'
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$root = Split-Path -Parent $PSScriptRoot
$backend = Join-Path $root 'backend'
if ($Count -lt 1) { throw 'Count must be at least 1' }
if ([string]::IsNullOrWhiteSpace($OutputDir)) { $OutputDir = Join-Path $root 'dist\benchmarks' }
$OutputDir = [IO.Path]::GetFullPath($OutputDir)
if (-not (Test-Path -LiteralPath $OutputDir)) { New-Item -ItemType Directory -Path $OutputDir -Force | Out-Null }

if ([string]::IsNullOrWhiteSpace($Packages)) {
    $packageList = @(
        './cmd/mirrpane'
        './internal/decode'
        './internal/mpegts'
        './internal/protocol'
        './internal/record'
        './internal/yuv'
    )
} else {
    $packageList = @($Packages -split '[,;\s]+' | Where-Object { $_ })
}
for ($i = 0; $i -lt $packageList.Count; $i++) {
    if ($packageList[$i] -notmatch '^\.(/|$)') { $packageList[$i] = "./$($packageList[$i])" }
}

# --- machine and toolchain information -----------------------------------------
function Get-CimSafe([string]$Class, [string[]]$Properties) {
    try { return @(Get-CimInstance -ClassName $Class -ErrorAction Stop | Select-Object $Properties) }
    catch { return @() }
}

$machine = [ordered]@{}
try {
    $os = @(Get-CimSafe 'Win32_OperatingSystem' @('Caption', 'Version', 'BuildNumber', 'OSArchitecture', 'TotalVisibleMemorySize')) | Select-Object -First 1
    if ($os) {
        $machine.os = ("{0} ({1}, build {2}, {3})" -f $os.Caption.Trim(), $os.Version, $os.BuildNumber, $os.OSArchitecture)
        $machine.memoryGB = [math]::Round(([double]$os.TotalVisibleMemorySize / 1MB), 1)
    }
} catch { }
try {
    $cpus = @(Get-CimSafe 'Win32_Processor' @('Name', 'NumberOfCores', 'NumberOfLogicalProcessors', 'MaxClockSpeed'))
    if ($cpus.Count -gt 0) {
        $machine.cpu = ($cpus | ForEach-Object { $_.Name.Trim() } | Select-Object -Unique) -join '; '
        $machine.cpuCores = [int](($cpus | Measure-Object -Property NumberOfCores -Sum).Sum)
        $machine.cpuLogicalProcessors = [int](($cpus | Measure-Object -Property NumberOfLogicalProcessors -Sum).Sum)
        $machine.cpuMaxClockMHz = [int](($cpus | Measure-Object -Property MaxClockSpeed -Maximum).Maximum)
    }
} catch { }
try {
    $gpus = @(Get-CimSafe 'Win32_VideoController' @('Name', 'DriverVersion', 'AdapterRAM'))
    if ($gpus.Count -gt 0) {
        $machine.gpu = (@($gpus | ForEach-Object { "$($_.Name.Trim()) (driver $($_.DriverVersion))" })) -join '; '
    }
} catch { }
$machine.powerShell = $PSVersionTable.PSVersion.ToString()
$machine.platform = [System.Runtime.InteropServices.RuntimeInformation]::OSDescription
$machine.processorCount = [Environment]::ProcessorCount

$goVersion = ''
try { $goVersion = ((& go version 2>&1 | Out-String).Trim()) } catch { }
$machine.go = $goVersion
$commit = ''
$dirty = $false
try {
    $commit = ((& git -C $root rev-parse HEAD 2>$null | Out-String).Trim())
    $status = @(& git -C $root status --porcelain 2>$null)
    $dirty = $status.Count -gt 0
    $branch = ((& git -C $root rev-parse --abbrev-ref HEAD 2>$null | Out-String).Trim())
} catch { $branch = '' }
$version = ''
try { $version = (Get-Content -LiteralPath (Join-Path $root 'VERSION') -Raw).Trim() } catch { }
$machine.gitCommit = $commit
$machine.gitBranch = $branch
$machine.gitDirty = $dirty
$machine.version = $version

# --- FFmpeg runtime for the decode benchmarks ----------------------------------
$previousCGO = $env:CGO_ENABLED
$previousFfmpeg = $env:MIRRPANE_FFMPEG_DIR
$env:CGO_ENABLED = '0'
$ffmpegUsed = ''
try {
    if (-not [string]::IsNullOrWhiteSpace($FfmpegDir)) {
        $ffmpegUsed = [IO.Path]::GetFullPath($FfmpegDir)
    } elseif (-not [string]::IsNullOrWhiteSpace($env:MIRRPANE_FFMPEG_DIR)) {
        $ffmpegUsed = $env:MIRRPANE_FFMPEG_DIR
    } else {
        $fetchFfmpeg = Join-Path $root 'scripts\fetch-ffmpeg.ps1'
        if (Test-Path -LiteralPath $fetchFfmpeg -PathType Leaf) {
            try {
                $ffmpegUsed = [string]@(& $fetchFfmpeg -Pinned -PassThru)[-1]
            } catch {
                Write-Warning "FFmpeg runtime unavailable; decode benchmarks may skip ($($_.Exception.Message))"
            }
        }
    }
    if ($ffmpegUsed) { $env:MIRRPANE_FFMPEG_DIR = $ffmpegUsed }
    $machine.ffmpegDir = $ffmpegUsed

    # --- run the benchmarks ------------------------------------------------------
    $goArgs = @('test', '-json', '-run', '^$', '-bench', $Bench, '-benchmem', '-count', "$Count", '-timeout', $Timeout)
    if (-not [string]::IsNullOrWhiteSpace($Benchtime)) { $goArgs += @('-benchtime', $Benchtime) }
    $goArgs += $packageList
    Write-Host ("running: go {0} (in {1})" -f ($goArgs -join ' '), $backend)
    Push-Location $backend
    try {
        $rawLines = @(& go @goArgs 2>&1 | ForEach-Object { $_.ToString() })
        $goExit = $LASTEXITCODE
    } finally { Pop-Location }
} finally {
    $env:CGO_ENABLED = $previousCGO
    if ($null -eq $previousFfmpeg) { Remove-Item Env:MIRRPANE_FFMPEG_DIR -ErrorAction SilentlyContinue }
    else { $env:MIRRPANE_FFMPEG_DIR = $previousFfmpeg }
}

$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$base = Join-Path $OutputDir "benchmark-$stamp"
$rawPath = "$base.raw.jsonl"
$jsonPath = "$base.json"
$mdPath = "$base.md"
[IO.File]::WriteAllText($rawPath, (($rawLines -join "`n") + "`n"), [Text.UTF8Encoding]::new($false))

# --- parse the go test -json stream --------------------------------------------
# `go test -json` may split one benchmark result line across several `output`
# events (the name + iteration count and the metrics can arrive separately),
# so accumulate output per package/test and parse complete lines.
$completeLines = [System.Collections.Generic.List[object]]::new()
$buffers = @{}
foreach ($line in $rawLines) {
    if ([string]::IsNullOrWhiteSpace($line) -or -not $line.StartsWith('{')) { continue }
    try { $ev = $line | ConvertFrom-Json } catch { continue }
    if ($ev.Action -ne 'output' -or -not $ev.Output) { continue }
    $bufferKey = "$($ev.Package)|$($ev.Test)"
    if (-not $buffers.ContainsKey($bufferKey)) { $buffers[$bufferKey] = '' }
    $buffers[$bufferKey] += [string]$ev.Output
    while (($newline = $buffers[$bufferKey].IndexOf("`n")) -ge 0) {
        $text = $buffers[$bufferKey].Substring(0, $newline).TrimEnd("`r")
        $buffers[$bufferKey] = $buffers[$bufferKey].Substring($newline + 1)
        if ($text -match '^Benchmark\S+\s+\d+\s+') {
            $completeLines.Add([pscustomobject]@{ Package = [string]$ev.Package; Text = $text })
        }
    }
}
foreach ($bufferKey in @($buffers.Keys)) {
    $text = $buffers[$bufferKey].TrimEnd("`r")
    if ($text -match '^Benchmark\S+\s+\d+\s+') {
        $pkg = $bufferKey.Substring(0, $bufferKey.IndexOf('|'))
        $completeLines.Add([pscustomobject]@{ Package = $pkg; Text = $text })
    }
}

$benchmarks = [ordered]@{}
$modulePrefix = 'github.com/Miku0139oao/MirrPane/backend/'
foreach ($item in $completeLines) {
    $match = [regex]::Match($item.Text, '^(?<name>Benchmark\S+)\s+(?<iters>\d+)\s+(?<rest>.+)$')
    if (-not $match.Success) { continue }
    $name = $match.Groups['name'].Value
    $iters = [long]$match.Groups['iters'].Value
    $tokens = @($match.Groups['rest'].Value.Trim() -split '\s+')
    $metrics = [ordered]@{}
    for ($i = 0; $i + 1 -lt $tokens.Count; $i += 2) {
        $value = 0.0
        if (-not [double]::TryParse($tokens[$i], [Globalization.NumberStyles]::Float, [Globalization.CultureInfo]::InvariantCulture, [ref]$value)) { continue }
        $unit = $tokens[$i + 1]
        $metrics[$unit] = $value
    }
    if ($metrics.Count -eq 0) { continue }
    $package = $item.Package
    if ($package.StartsWith($modulePrefix)) { $package = $package.Substring($modulePrefix.Length) }
    $key = "$package $name"
    if (-not $benchmarks.Contains($key)) {
        $benchmarks[$key] = [ordered]@{ package = $package; name = $name; samples = [System.Collections.Generic.List[object]]::new() }
    }
    $benchmarks[$key].samples.Add([ordered]@{ iterations = $iters; metrics = $metrics })
}

function Get-Median([double[]]$Values) {
    if ($Values.Count -eq 0) { return $null }
    $sorted = @($Values | Sort-Object)
    $mid = [int][math]::Floor($sorted.Count / 2)
    if ($sorted.Count % 2 -eq 1) { return $sorted[$mid] }
    return ($sorted[$mid - 1] + $sorted[$mid]) / 2.0
}

function Format-Number([double]$Value, [string]$Unit) {
    $digits = 2
    if ($Unit -in @('B/op', 'allocs/op')) { $digits = 0 }
    elseif ($Value -ge 1000) { $digits = 0 }
    elseif ($Value -ge 100) { $digits = 1 }
    return $Value.ToString("F$digits", [Globalization.CultureInfo]::InvariantCulture)
}

$preferredUnits = @('ns/op', 'convert-ns/op', 'MB/s', 'B/op', 'allocs/op')
$seenUnits = [System.Collections.Generic.HashSet[string]]::new()
foreach ($entry in $benchmarks.Values) {
    foreach ($sample in $entry.samples) { foreach ($unit in $sample.metrics.Keys) { [void]$seenUnits.Add($unit) } }
}
$units = [System.Collections.Generic.List[string]]::new()
foreach ($u in $preferredUnits) { if ($seenUnits.Contains($u)) { $units.Add($u) } }
foreach ($u in @($seenUnits | Where-Object { $_ -notin $preferredUnits } | Sort-Object)) { $units.Add($u) }

# --- structured JSON + Markdown report -----------------------------------------
$summaries = [System.Collections.Generic.List[object]]::new()
foreach ($key in $benchmarks.Keys) {
    $entry = $benchmarks[$key]
    $summaryMetrics = [ordered]@{}
    $medianIters = 0.0
    $allIterations = @()
    foreach ($sample in $entry.samples) { $allIterations += $sample.iterations }
    $medianIters = [math]::Round((Get-Median ([double[]]$allIterations)))
    foreach ($unit in $units) {
        $vals = @()
        foreach ($sample in $entry.samples) {
            if ($sample.metrics.Contains($unit)) { $vals += [double]$sample.metrics[$unit] }
        }
        if ($vals.Count -gt 0) {
            $sorted = @($vals | Sort-Object)
            $summaryMetrics[$unit] = [ordered]@{
                median = Get-Median ([double[]]$vals)
                min = $sorted[0]
                max = $sorted[-1]
                samples = $vals.Count
            }
        }
    }
    $summaries.Add([ordered]@{
            package = $entry.package
            name = $entry.name
            samples = $entry.samples.Count
            iterationsMedian = $medianIters
            metrics = $summaryMetrics
            runs = @($entry.samples)
        })
}

$generatedAt = (Get-Date).ToString('o')
$command = "go $($goArgs -join ' ')"
$report = [ordered]@{
    generatedAt = $generatedAt
    machine = $machine
    command = $command
    count = $Count
    bench = $Bench
    benchtime = $Benchtime
    timeout = $Timeout
    packages = $packageList
    goExitCode = $goExit
    benchmarks = @($summaries)
    rawJsonLines = [IO.Path]::GetFileName($rawPath)
}
[IO.File]::WriteAllText($jsonPath, ($report | ConvertTo-Json -Depth 10) + "`n", [Text.UTF8Encoding]::new($false))

$md = [System.Text.StringBuilder]::new()
[void]$md.AppendLine('# MirrPane Go benchmarks')
[void]$md.AppendLine('')
[void]$md.AppendLine("Generated: $generatedAt")
[void]$md.AppendLine('')
[void]$md.AppendLine('## Environment')
[void]$md.AppendLine('')
[void]$md.AppendLine("- OS: $($machine.os)")
if ($machine.cpu) { [void]$md.AppendLine("- CPU: $($machine.cpu) ($($machine.cpuCores) cores / $($machine.cpuLogicalProcessors) threads)") }
if ($machine.memoryGB) { [void]$md.AppendLine("- Memory: $($machine.memoryGB) GB") }
if ($machine.gpu) { [void]$md.AppendLine("- GPU: $($machine.gpu)") }
[void]$md.AppendLine("- Go: $($machine.go)")
if ($commit) { [void]$md.AppendLine("- Git: $commit on $branch$(if ($dirty) { ' (working tree had local changes)' })") }
if ($version) { [void]$md.AppendLine("- Version file: $version") }
if ($machine.ffmpegDir) { [void]$md.AppendLine("- FFmpeg runtime: $($machine.ffmpegDir)") }
[void]$md.AppendLine("- PowerShell: $($machine.powerShell)")
[void]$md.AppendLine('')
[void]$md.AppendLine('## Command')
[void]$md.AppendLine('')
[void]$md.AppendLine('```text')
[void]$md.AppendLine("cd backend")
[void]$md.AppendLine($command)
[void]$md.AppendLine('```')
[void]$md.AppendLine('')
[void]$md.AppendLine("Each benchmark ran $Count times (-benchmem -count $Count); the table shows the median of the samples. Raw samples and min/max are in ``$([IO.Path]::GetFileName($jsonPath))``; the complete stream is in ``$([IO.Path]::GetFileName($rawPath))``.")
[void]$md.AppendLine('')
[void]$md.AppendLine('## Results')
[void]$md.AppendLine('')
if ($summaries.Count -eq 0) {
    [void]$md.AppendLine('No benchmark results were parsed. Check the raw output file for build errors or skipped benchmarks.')
} else {
    $header = @('Benchmark', 'Package', 'Iterations') + @($units)
    [void]$md.AppendLine('| ' + ($header -join ' | ') + ' |')
    [void]$md.AppendLine('| ' + (($header | ForEach-Object { ':---' }) -join ' | ') + ' |')
    foreach ($s in $summaries) {
        $cells = @("``$($s.name)``", $s.package, "$($s.iterationsMedian)")
        foreach ($unit in $units) {
            if ($s.metrics.Contains($unit)) { $cells += (Format-Number ([double]$s.metrics[$unit].median) $unit) }
            else { $cells += '-' }
        }
        [void]$md.AppendLine('| ' + ($cells -join ' | ') + ' |')
    }
}
[void]$md.AppendLine('')
[void]$md.AppendLine('## Notes')
[void]$md.AppendLine('')
[void]$md.AppendLine('- These are single-machine measurements; compare commits on the same hardware and power profile.')
[void]$md.AppendLine('- Benchmarks that need a hardware encoder or the FFmpeg runtime are skipped (or fail) when the environment lacks them; see the raw output file.')
[void]$md.AppendLine('- The benchmark list and their meaning are described in `docs/benchmarks.md` / `docs/benchmarks.en.md`.')
if ($goExit -ne 0) { [void]$md.AppendLine("- ``go test`` exited with code $goExit; some packages or benchmarks failed.") }
[IO.File]::WriteAllText($mdPath, $md.ToString(), [Text.UTF8Encoding]::new($false))

Write-Host ("benchmarks parsed: {0}; go test exit code {1}" -f $summaries.Count, $goExit)
Write-Host "wrote $mdPath"
Write-Host "wrote $jsonPath"
Write-Host "wrote $rawPath"
if ($goExit -ne 0) { throw "go test exited with code $goExit; see $rawPath" }
