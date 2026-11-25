# External S12 cycle collector. A single background PowerShell is created with
# CreateNoWindow; it does not make a new console for each sample.
param(
    [ValidateSet('Start', 'Run', 'Status', 'Stop', 'SelfTest')]
    [string]$Action = 'Status',
    [string]$OutputDirectory,
    [ValidateRange(1, 10)][int]$IntervalMinutes = 2,
    [ValidateRange(30, 720)][int]$DurationMinutes = 240
)
$ErrorActionPreference = 'Stop'
$metadataName = 'cycle.json'

function Resolve-CycleDirectory([string]$path) {
    if (-not $path) { throw 'OutputDirectory is required.' }
    $target = [IO.Path]::GetFullPath($path)
    $workspaceTmp = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../tmp'))
    if (-not $target.StartsWith($workspaceTmp + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) {
        throw 'Cycle output must be a subdirectory of this working copy tmp directory.'
    }
    return $target
}

function Convert-UtcDate([object]$value) {
    if ($value -is [DateTime]) { return $value.ToUniversalTime() }
    return [DateTime]::ParseExact([string]$value, 'o',
        [Globalization.CultureInfo]::InvariantCulture,
        [Globalization.DateTimeStyles]::RoundtripKind).ToUniversalTime()
}

function Read-Cycle([string]$directory) {
    $path = Join-Path $directory $metadataName
    if (-not (Test-Path -LiteralPath $path -PathType Leaf)) { throw "Missing cycle metadata: $path" }
    $cycle = Get-Content -LiteralPath $path -Raw | ConvertFrom-Json
    if ($cycle.schema -ne 'filees.desktop-memory-cycle/v1' -or
        -not [string]$cycle.started_utc -or -not [string]$cycle.ends_utc -or
        $cycle.interval_minutes -lt 1 -or $cycle.interval_minutes -gt 10) {
        throw 'Invalid cycle metadata.'
    }
    $start = Convert-UtcDate $cycle.started_utc
    $end = Convert-UtcDate $cycle.ends_utc
    if ($end -le $start) { throw 'Invalid cycle time range.' }
    return $cycle
}

function New-RunnerStartInfo([string]$directory) {
    $startInfo = [Diagnostics.ProcessStartInfo]::new()
    $startInfo.FileName = Join-Path $env:SystemRoot 'System32/WindowsPowerShell/v1.0/powershell.exe'
    $startInfo.Arguments = '-NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "{0}" -Action Run -OutputDirectory "{1}"' -f $PSCommandPath, $directory
    $startInfo.UseShellExecute = $false
    $startInfo.CreateNoWindow = $true
    $startInfo.WindowStyle = [Diagnostics.ProcessWindowStyle]::Hidden
    return $startInfo
}

if ($Action -eq 'SelfTest') {
    $directory = Join-Path ([IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../tmp'))) 's12-selftest'
    $startInfo = New-RunnerStartInfo $directory
    if ($startInfo.UseShellExecute -or -not $startInfo.CreateNoWindow -or
        $startInfo.WindowStyle -ne [Diagnostics.ProcessWindowStyle]::Hidden -or
        $startInfo.Arguments -notlike '*-Action Run*' -or
        -not (Test-Path -LiteralPath (Join-Path $PSScriptRoot 'measure-desktop-memory.ps1') -PathType Leaf)) {
        throw 'Hidden runner configuration failed validation.'
    }
    $startInfo.Arguments = '-NoLogo -NoProfile -NonInteractive -Command "Start-Sleep -Seconds 2"'
    $testProcess = [Diagnostics.Process]::Start($startInfo)
    if ($null -eq $testProcess) { throw 'Hidden process did not start.' }
    Start-Sleep -Milliseconds 250
    $testProcess.Refresh()
    $windowHandle = $testProcess.MainWindowHandle
    $testProcess.WaitForExit()
    if ($windowHandle -ne [IntPtr]::Zero -or $testProcess.ExitCode -ne 0) {
        throw 'Hidden process test failed.'
    }
    'hidden process test passed; no FileES counters sampled'
    return
}

$directory = Resolve-CycleDirectory $OutputDirectory

if ($Action -eq 'Start') {
    $globalLockPath = Join-Path ([IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../tmp'))) 'desktop-memory-cycle.lock'
    try {
        $probe = [IO.File]::Open($globalLockPath, [IO.FileMode]::OpenOrCreate,
            [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
        $probe.Dispose()
    } catch [IO.IOException] { throw 'Another desktop memory cycle is already running.' }
    if (Test-Path -LiteralPath $directory) {
        if (@(Get-ChildItem -LiteralPath $directory -Force).Count -gt 0) {
            throw 'Use a new empty cycle directory; existing samples are never replaced.'
        }
    }
    [void][IO.Directory]::CreateDirectory($directory)
    $start = [DateTime]::UtcNow.AddSeconds(3)
    $cycle = [ordered]@{
        schema = 'filees.desktop-memory-cycle/v1'
        started_utc = $start.ToString('o')
        ends_utc = $start.AddMinutes($DurationMinutes).ToString('o')
        interval_minutes = $IntervalMinutes
        sampler = 'measure-desktop-memory.ps1'
    }
    $json = $cycle | ConvertTo-Json -Depth 4
    $stream = [IO.File]::Open((Join-Path $directory $metadataName), [IO.FileMode]::CreateNew, [IO.FileAccess]::Write, [IO.FileShare]::Read)
    try {
        $bytes = [Text.UTF8Encoding]::new($false).GetBytes($json)
        $stream.Write($bytes, 0, $bytes.Length)
        $stream.Flush($true)
    } finally { $stream.Dispose() }
    $runner = [Diagnostics.Process]::Start((New-RunnerStartInfo $directory))
    if ($null -eq $runner) { throw 'Hidden runner did not start.' }
    [ordered]@{ output_directory = $directory; runner_pid = $runner.Id; started_utc = $cycle.started_utc; ends_utc = $cycle.ends_utc; interval_minutes = $IntervalMinutes } | ConvertTo-Json
    return
}

$cycle = Read-Cycle $directory
if ($Action -eq 'Status') {
    $samples = @(Get-ChildItem -LiteralPath $directory -Filter '*.json' -File |
        Where-Object Name -notlike '*.marker.json' | Where-Object Name -ne $metadataName)
    $running = $false
    $lockPath = Join-Path $directory 'runner.lock'
    if (Test-Path -LiteralPath $lockPath) {
        try {
            $probe = [IO.File]::Open($lockPath, [IO.FileMode]::Open, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
            $probe.Dispose()
        } catch [IO.IOException] { $running = $true }
    }
    [ordered]@{ running = $running; samples = $samples.Count; started_utc = $cycle.started_utc; ends_utc = $cycle.ends_utc; last_sample = if ($samples.Count) { ($samples | Sort-Object Name | Select-Object -Last 1).Name } else { $null } } | ConvertTo-Json
    return
}
if ($Action -eq 'Stop') {
    [IO.File]::WriteAllText((Join-Path $directory 'stop.request'), [DateTime]::UtcNow.ToString('o'), [Text.UTF8Encoding]::new($false))
    'stop requested; cycle files preserved'
    return
}

# Run is called only by the hidden child. It holds one lock for the full cycle.
$workspaceTmp = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../tmp'))
$globalLock = $null
try {
    $globalLock = [IO.File]::Open((Join-Path $workspaceTmp 'desktop-memory-cycle.lock'),
        [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
} catch [IO.IOException] {
    $event = [ordered]@{ utc = [DateTime]::UtcNow.ToString('o'); status = 'missing'; reason = 'another_cycle_running' }
    [IO.File]::AppendAllText((Join-Path $directory 'collector-events.jsonl'),
        (($event | ConvertTo-Json -Compress) + [Environment]::NewLine),
        [Text.UTF8Encoding]::new($false))
    return
}
$lock = $null
try {
    $lock = [IO.File]::Open((Join-Path $directory 'runner.lock'),
        [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
} catch [IO.IOException] { $globalLock.Dispose(); return }
try {
    $start = Convert-UtcDate $cycle.started_utc
    $end = Convert-UtcDate $cycle.ends_utc
    $next = $start
    $sampler = Join-Path $PSScriptRoot 'measure-desktop-memory.ps1'
    while ($true) {
        $now = [DateTime]::UtcNow
        if ((Test-Path -LiteralPath (Join-Path $directory 'stop.request')) -or $now -ge $end) { break }
        if ($now -ge $next) {
            try { & $sampler -OutputDirectory $directory | Out-Null }
            catch {
                # A failed read is a missing observation, never a zero sample.
                $event = [ordered]@{ utc = [DateTime]::UtcNow.ToString('o'); status = 'missing'; reason = 'sampler_failure' }
                [IO.File]::AppendAllText((Join-Path $directory 'collector-events.jsonl'),
                    (($event | ConvertTo-Json -Compress) + [Environment]::NewLine),
                    [Text.UTF8Encoding]::new($false))
            }
            $next = $next.AddMinutes([int]$cycle.interval_minutes)
            while ($next -le [DateTime]::UtcNow) { $next = $next.AddMinutes([int]$cycle.interval_minutes) }
            continue
        }
        Start-Sleep -Seconds 2
    }
} finally { $lock.Dispose(); $globalLock.Dispose() }
