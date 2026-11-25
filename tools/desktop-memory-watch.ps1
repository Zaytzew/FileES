# Continuous, read-only desktop memory observation. The scheduled action uses
# wscript.exe so each short PowerShell sampling process has no visible console.
param(
    [ValidateSet('Sample', 'Install', 'Status', 'Pause', 'Resume')]
    [string]$Action = 'Status'
)
$ErrorActionPreference = 'Stop'
$taskName = 'FileES Desktop Memory Watch'
$root = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../tmp/desktop-memory-watch'))
$sampleRoot = Join-Path $root 'samples'
$startRoot = Join-Path $root 'starts'
$launcher = Join-Path $PSScriptRoot 'desktop-memory-watch-launch.vbs'
$sampler = Join-Path $PSScriptRoot 'measure-desktop-memory.ps1'

function Write-UniqueJson([string]$path, [object]$value) {
    $json = $value | ConvertTo-Json -Depth 5
    $stream = [IO.File]::Open($path, [IO.FileMode]::CreateNew,
        [IO.FileAccess]::Write, [IO.FileShare]::Read)
    try {
        $bytes = [Text.UTF8Encoding]::new($false).GetBytes($json)
        $stream.Write($bytes, 0, $bytes.Length)
        $stream.Flush($true)
    } finally { $stream.Dispose() }
}

function Get-Task {
    Get-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
}

if ($Action -eq 'Sample') {
    [void][IO.Directory]::CreateDirectory($root)
    [void][IO.Directory]::CreateDirectory($sampleRoot)
    [void][IO.Directory]::CreateDirectory($startRoot)
    $lock = $null
    try {
        $lock = [IO.File]::Open((Join-Path $root 'sample.lock'),
            [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite,
            [IO.FileShare]::None)
    } catch [IO.IOException] { return }
    $sampleReady = $false
    try {
        $day = Join-Path $sampleRoot ([DateTime]::UtcNow.ToString('yyyy-MM-dd'))
        $json = & $sampler -OutputDirectory $day
        $sample = ($json | Out-String) | ConvertFrom-Json
        if ($sample.schema -ne 'filees.desktop-memory-sample/v2') {
            throw 'Unexpected sampler schema.'
        }
        $sampleReady = $true
        # A process identity (PID and start time) is the series boundary. The
        # image hash ties a GUI or filees series to its build; the daemon is
        # sometimes deployed alone, so it is not inferred from the GUI.
        # Short-lived filees command processes get a record too and are never
        # called a daemon here; analysis separates them by lifetime.
        foreach ($gui in @($sample.processes | Where-Object { $_.name -in 'filees-gui-wails', 'filees' })) {
            $started = ([DateTime]$gui.started_utc).ToUniversalTime()
            $name = '{0}_{1}.start.json' -f $started.ToString('yyyyMMddTHHmmssfffffffZ'), $gui.pid
            $path = Join-Path $startRoot $name
            if (Test-Path -LiteralPath $path) { continue }
            $imageHash = $null
            if ($gui.image -and (Test-Path -LiteralPath $gui.image -PathType Leaf)) {
                try { $imageHash = (Get-FileHash -LiteralPath $gui.image -Algorithm SHA256).Hash.ToLowerInvariant() }
                catch { } # The process series remains valid without a file hash.
            }
            $event = [ordered]@{
                schema = 'filees.desktop-memory-start/v1'
                observed_utc = ([DateTime]$sample.sampled_utc).ToUniversalTime().ToString('o')
                process_name = $gui.name
                pid = [int]$gui.pid
                started_utc = $started.ToString('o')
                image_version = $gui.image_version
                image_sha256_at_observation = $imageHash
            }
            try { Write-UniqueJson $path $event }
            catch [IO.IOException] { } # A concurrent or retried invocation won.
        }
    } catch {
        $event = [ordered]@{
            utc = [DateTime]::UtcNow.ToString('o')
            status = if ($sampleReady) { 'marker_error' } else { 'missing' }
            reason = if ($sampleReady) { 'start_marker_failure' } else { 'sampler_failure' }
        }
        [IO.File]::AppendAllText((Join-Path $root 'collector-events.jsonl'),
            (($event | ConvertTo-Json -Compress) + [Environment]::NewLine),
            [Text.UTF8Encoding]::new($false))
        throw
    } finally { $lock.Dispose() }
    return
}

if ($Action -eq 'Install') {
    if (Get-Task) { throw "Task already exists: $taskName" }
    if (-not (Test-Path -LiteralPath $launcher -PathType Leaf) -or
        -not (Test-Path -LiteralPath $sampler -PathType Leaf)) {
        throw 'Watcher files are missing.'
    }
    [void][IO.Directory]::CreateDirectory($root)
    $trigger = New-ScheduledTaskTrigger -Once -At (Get-Date).AddMinutes(1) `
        -RepetitionInterval (New-TimeSpan -Minutes 2) `
        -RepetitionDuration (New-TimeSpan -Days 3650)
    $actionArgs = '//B //Nologo "{0}"' -f $launcher
    $taskAction = New-ScheduledTaskAction `
        -Execute (Join-Path $env:SystemRoot 'System32/wscript.exe') `
        -Argument $actionArgs -WorkingDirectory $PSScriptRoot
    $principal = New-ScheduledTaskPrincipal `
        -UserId ([Security.Principal.WindowsIdentity]::GetCurrent().Name) `
        -LogonType Interactive -RunLevel Limited
    $settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew `
        -StartWhenAvailable -Hidden -ExecutionTimeLimit (New-TimeSpan -Minutes 3) `
        -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
    Register-ScheduledTask -TaskName $taskName -Action $taskAction -Trigger $trigger `
        -Principal $principal -Settings $settings -Description `
        'Read-only FileES memory samples every two minutes, without console windows.' | Out-Null
    Start-ScheduledTask -TaskName $taskName
    [ordered]@{ task_name = $taskName; data_directory = $root; interval_minutes = 2 } | ConvertTo-Json
    return
}

if ($Action -eq 'Pause') {
    Disable-ScheduledTask -TaskName $taskName | Out-Null
    'watch paused; all samples and start markers preserved'
    return
}
if ($Action -eq 'Resume') {
    Enable-ScheduledTask -TaskName $taskName | Out-Null
    Start-ScheduledTask -TaskName $taskName
    'watch resumed'
    return
}

$task = Get-Task
$latestDay = Get-ChildItem -LiteralPath $sampleRoot -Directory -ErrorAction SilentlyContinue |
    Sort-Object Name | Select-Object -Last 1
$latestSample = if ($latestDay) {
    Get-ChildItem -LiteralPath $latestDay.FullName -Filter '*.json' -File |
        Sort-Object Name | Select-Object -Last 1
} else { $null }
$latestStart = Get-ChildItem -LiteralPath $startRoot -Filter '*.start.json' -File -ErrorAction SilentlyContinue |
    Sort-Object Name | Select-Object -Last 1
[ordered]@{
    task_name = $taskName
    task_state = if ($task) { [string]$task.State } else { 'not_installed' }
    data_directory = $root
    latest_sample = if ($latestSample) { $latestSample.Name } else { $null }
    latest_sample_day = if ($latestDay) { $latestDay.Name } else { $null }
    latest_start = if ($latestStart) { $latestStart.Name } else { $null }
} | ConvertTo-Json
