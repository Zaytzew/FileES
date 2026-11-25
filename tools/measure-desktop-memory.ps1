# One read-only sample or a content-free workload marker. No IPC, process
# control, GC or access to memory contents. The cycle and scheduled watch
# launchers keep their PowerShell sampling process windowless.
param(
    [string]$OutputDirectory,
    [ValidateSet('baseline', 'work_start', 'work_end', 'quiet_start', 'cycle_end')]
    [string]$MarkerPhase,
    [Nullable[int]]$RepositoryCount,
    [Nullable[int]]$ItemCount,
    [Nullable[long]]$PayloadBytes
)
$ErrorActionPreference = 'Stop'

function Write-UniqueJson([string]$directory, [DateTime]$utc, [string]$suffix, [object]$value) {
    $file = Join-Path $directory ($utc.ToString('yyyyMMddTHHmmssfffffffZ') + $suffix)
    $json = $value | ConvertTo-Json -Depth 6
    $stream = [IO.File]::Open($file, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write, [IO.FileShare]::Read)
    try {
        $bytes = [Text.UTF8Encoding]::new($false).GetBytes($json)
        $stream.Write($bytes, 0, $bytes.Length)
        $stream.Flush($true)
    } finally { $stream.Dispose() }
    return $json
}

$target = $null
if ($OutputDirectory) {
    $target = [IO.Path]::GetFullPath($OutputDirectory)
    $workspaceTmp = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../tmp'))
    if (-not $target.StartsWith($workspaceTmp + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) {
        throw 'Sample output must be a subdirectory of this working copy tmp directory.'
    }
    [void][IO.Directory]::CreateDirectory($target)
}

if ($MarkerPhase) {
    if (-not $target) { throw 'A workload marker requires OutputDirectory.' }
    foreach ($count in @($RepositoryCount, $ItemCount, $PayloadBytes)) {
        if ($null -ne $count -and $count -lt 0) { throw 'Workload counts cannot be negative.' }
    }
    $now = [DateTime]::UtcNow
    $marker = [ordered]@{
        schema = 'filees.desktop-memory-marker/v1'
        marked_utc = $now.ToString('o')
        phase = $MarkerPhase
        repository_count = $RepositoryCount
        item_count = $ItemCount
        payload_bytes = $PayloadBytes
    }
    Write-UniqueJson $target $now '.marker.json' $marker
    return
}
if ($PSBoundParameters.ContainsKey('RepositoryCount') -or $PSBoundParameters.ContainsKey('ItemCount') -or $PSBoundParameters.ContainsKey('PayloadBytes')) {
    throw 'Workload counts require MarkerPhase.'
}

$sampleErrors = [System.Collections.Generic.List[string]]::new()
$snapshot = @(Get-Process -ErrorAction Stop)
$roots = @($snapshot | Where-Object { $_.ProcessName -in @('filees', 'filees-gui-wails', 'filees-launch') })
$selected = [System.Collections.Generic.HashSet[int]]::new()
foreach ($proc in $roots) { [void]$selected.Add($proc.Id) }
$webviewDiscovery = 'available'
$processMetadata = @{}
try {
    # Request only identity, parent, and cumulative I/O counters; no command lines.
    $tree = @(Get-CimInstance Win32_Process -Property Name, ProcessId, ParentProcessId, CreationDate, ReadTransferCount, WriteTransferCount)
    foreach ($node in $tree) { $processMetadata[[int]$node.ProcessId] = $node }
    $parents = [System.Collections.Generic.HashSet[int]]::new()
    foreach ($proc in $roots | Where-Object ProcessName -eq 'filees-gui-wails') { [void]$parents.Add($proc.Id) }
    do {
        $added = $false
        foreach ($node in $tree) {
            if ($node.Name -eq 'msedgewebview2.exe' -and $parents.Contains([int]$node.ParentProcessId) -and $parents.Add([int]$node.ProcessId)) {
                [void]$selected.Add([int]$node.ProcessId)
                $added = $true
            }
        }
    } while ($added)
} catch {
    $webviewDiscovery = 'unavailable'
    $sampleErrors.Add('WebView2 parent discovery: ' + $_.Exception.Message)
}
$entries = @(
    foreach ($proc in $snapshot | Where-Object { $selected.Contains($_.Id) }) {
        try {
            $proc.Refresh()
            $started = $proc.StartTime.ToUniversalTime()
            $startedUtc = $started.ToString('o')
            $imagePath = $null
            $imageVersion = $null
            try {
                $image = $proc.MainModule
                $imagePath = $image.FileName
                $imageVersion = $image.FileVersionInfo.FileVersion
            } catch { $sampleErrors.Add('Process ' + $proc.Id + ' image metadata: ' + $_.Exception.Message) }
            $cpuMilliseconds = $null
            try { $cpuMilliseconds = [long]$proc.TotalProcessorTime.TotalMilliseconds }
            catch { $sampleErrors.Add('Process ' + $proc.Id + ' CPU counter: ' + $_.Exception.Message) }
            $readBytes = $null
            $writeBytes = $null
            if ($processMetadata.ContainsKey($proc.Id)) {
                $node = $processMetadata[$proc.Id]
                # PID reuse between Get-Process and CIM must not attach another
                # process's cumulative I/O to this PID/start series.
                if ($null -ne $node.CreationDate -and
                    [Math]::Abs((([DateTime]$node.CreationDate).ToUniversalTime() - $started).TotalSeconds) -le 2) {
                    if ($null -ne $node.ReadTransferCount) { $readBytes = [long]$node.ReadTransferCount }
                    if ($null -ne $node.WriteTransferCount) { $writeBytes = [long]$node.WriteTransferCount }
                }
            }
            [ordered]@{
                name = $proc.ProcessName; pid = $proc.Id
                started_utc = $startedUtc
                private_bytes = $proc.PrivateMemorySize64; working_set_bytes = $proc.WorkingSet64
                handles = $proc.HandleCount; threads = $proc.Threads.Count
                cpu_milliseconds = $cpuMilliseconds
                read_bytes = $readBytes; write_bytes = $writeBytes
                image = $imagePath; image_version = $imageVersion
            }
        } catch { $sampleErrors.Add('Process ' + $proc.Id + ': ' + $_.Exception.Message) }
    }
)
$systemMemory = $null
try {
    $os = Get-CimInstance Win32_OperatingSystem -Property TotalVisibleMemorySize, FreePhysicalMemory
    $perf = Get-CimInstance Win32_PerfFormattedData_PerfOS_Memory -Property CommittedBytes, CommitLimit
    $systemMemory = [ordered]@{
        total_physical_bytes = [long]$os.TotalVisibleMemorySize * 1024
        free_physical_bytes = [long]$os.FreePhysicalMemory * 1024
        committed_bytes = [long]$perf.CommittedBytes; commit_limit_bytes = [long]$perf.CommitLimit
    }
} catch { $sampleErrors.Add('System memory: ' + $_.Exception.Message) }
$now = [DateTime]::UtcNow
$sample = [ordered]@{
    schema = 'filees.desktop-memory-sample/v2'; sampled_utc = $now.ToString('o')
    webview_discovery = $webviewDiscovery; processes = $entries
    system_memory = $systemMemory; errors = @($sampleErrors.ToArray())
}
$json = $sample | ConvertTo-Json -Depth 6
if ($target) {
    Write-UniqueJson $target $now '.json' $sample | Out-Null
}
$json
