#Requires -Version 7.0
<#
.SYNOPSIS
    Summarises a soak run directory written by soak/run-soak.ps1.
.DESCRIPTION
    Writes summary.txt in the run directory, and prints it:
      - the run: version, start, end, why it ended, exit code;
      - per symbol: records, first and last sample, the longest gap between
        consecutive samples, and how many gaps exceeded -GapSeconds; then the
        longest gaps across all symbols, with when they happened;
      - the log, rotated files included: records per level, and every
        distinct WARN and ERROR message (numbers folded to #) with its count
        and first and last time;
      - the process samples: memory, handles and threads at the start (after
        -WarmupMinutes), the end and their peak, and the change per hour.
    Can be run again on a finished run directory, or on one still running.
.PARAMETER RunDir
    The run directory.
.PARAMETER GapSeconds
    A gap between two samples of one symbol longer than this is counted.
    Default 2.5, for the soak config's 1 s interval.
.PARAMETER WarmupMinutes
    Samples before this are left out of the start values and the trend.
    Default 10.
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$RunDir,
    [double]$GapSeconds = 2.5,
    [int]$WarmupMinutes = 10
)

$ErrorActionPreference = 'Stop'
$inv = [Globalization.CultureInfo]::InvariantCulture
$out = [Collections.Generic.List[string]]::new()
function Say([string]$s = '') { $out.Add($s) }

# --- run -------------------------------------------------------------------
$runJson = Join-Path $RunDir 'run.json'
if (Test-Path $runJson) {
    $run = Get-Content $runJson -Raw | ConvertFrom-Json
    Say "Run $RunDir"
    Say "  version: $($run.version)$(if ($run.dirty) { ' (dirty tree)' })"
    Say "  started: $($run.started)"
    Say "  ended:   $(if ($run.ended) { $run.ended } else { '(still running)' })  reason: $($run.end_reason)  exit: $($run.exit_code)"
    Say "  grafana: service.instance.id=$($run.instance)"
    Say
}

# --- reading ---
# Reads a text file line by line: gzipped when it ends in .gz, else with
# shared read, since bento-ads may still have it open for writing.
function Read-Lines([string]$Path) {
    if ($Path.EndsWith('.gz')) {
        $fs = [IO.File]::OpenRead($Path)
        try {
            $gz = [IO.Compression.GZipStream]::new($fs, [IO.Compression.CompressionMode]::Decompress)
            $sr = [IO.StreamReader]::new($gz)
            while ($null -ne ($l = $sr.ReadLine())) { $l }
        } finally { $fs.Dispose() }
    } else {
        # Shared read: the live log may still be open for writing.
        $fs = [IO.FileStream]::new($Path, 'Open', 'Read', 'ReadWrite')
        try {
            $sr = [IO.StreamReader]::new($fs)
            while ($null -ne ($l = $sr.ReadLine())) { $l }
        } finally { $fs.Dispose() }
    }
}

# --- data ------------------------------------------------------------------
$dataFile = Join-Path $RunDir 'data.jsonl'
$symRe = [regex]'"symbol":"([^"]*)"'
$tsRe = [regex]'"timestamp":"([^"]*)"'
$stats = @{}
$gaps = [Collections.Generic.List[object]]::new()
$bad = 0
$lines = 0
if (Test-Path $dataFile) {
    foreach ($line in (Read-Lines $dataFile)) {
        $lines++
        $s = $symRe.Match($line); $t = $tsRe.Match($line)
        if (-not ($s.Success -and $t.Success)) { $bad++; continue }
        $ts = [DateTimeOffset]::Parse($t.Groups[1].Value, $inv)
        $st = $stats[$s.Groups[1].Value]
        if (-not $st) {
            $st = @{ n = 0; first = $ts; last = $ts; maxGap = 0.0; over = 0 }
            $stats[$s.Groups[1].Value] = $st
        } else {
            $gap = ($ts - $st.last).TotalSeconds
            if ($gap -gt $st.maxGap) { $st.maxGap = $gap }
            if ($gap -gt $GapSeconds) {
                $st.over++
                $gaps.Add([pscustomobject]@{ Symbol = $s.Groups[1].Value; From = $st.last; Seconds = $gap })
            }
            $st.last = $ts
        }
        $st.n++
    }
}
Say "Data: $lines records, $($stats.Count) symbols$(if ($bad) { ", $bad records without symbol or timestamp" })"
if ($stats.Count -gt 0) {
    Say ('  {0,-62} {1,8} {2,-19} {3,-19} {4,8} {5,6}' -f 'symbol', 'records', 'first', 'last', 'max gap', ">$GapSeconds s")
    foreach ($k in ($stats.Keys | Sort-Object)) {
        $st = $stats[$k]
        Say ('  {0,-62} {1,8} {2,-19} {3,-19} {4,7:F1}s {5,6}' -f $k, $st.n,
            $st.first.LocalDateTime.ToString('MM-dd HH:mm:ss'), $st.last.LocalDateTime.ToString('MM-dd HH:mm:ss'), $st.maxGap, $st.over)
    }
    if ($gaps.Count -gt 0) {
        Say "  longest gaps:"
        foreach ($g in ($gaps | Sort-Object Seconds -Descending | Select-Object -First 15)) {
            Say ('    {0,7:F1}s from {1}  {2}' -f $g.Seconds, $g.From.LocalDateTime.ToString('MM-dd HH:mm:ss.fff'), $g.Symbol)
        }
    }
}
Say

# --- log -------------------------------------------------------------------
$levelRe = [regex]'\blevel=(\w+)'
$msgRe = [regex]'\bmsg="((?:[^"\\]|\\.)*)"'
$timeRe = [regex]'^time=(\S+)'
$levels = @{}
$issues = @{}
$logFiles = @(Get-ChildItem -Path $RunDir -Filter 'bento-ads*.log*' | Sort-Object LastWriteTime)
foreach ($f in $logFiles) {
    foreach ($line in (Read-Lines $f.FullName)) {
        $lv = $levelRe.Match($line)
        if (-not $lv.Success) { continue }
        $level = $lv.Groups[1].Value.ToUpperInvariant()
        $levels[$level] = 1 + [int]$levels[$level]
        if ($level -in 'WARN', 'WARNING', 'ERROR') {
            $m = $msgRe.Match($line)
            $key = $level + ' ' + ([regex]::Replace($(if ($m.Success) { $m.Groups[1].Value } else { $line }), '\d+', '#'))
            $tm = $timeRe.Match($line)
            $when = if ($tm.Success) { $tm.Groups[1].Value } else { '' }
            $e = $issues[$key]
            if (-not $e) { $issues[$key] = @{ n = 1; first = $when; last = $when } } else { $e.n++; $e.last = $when }
        }
    }
}
Say ("Log: $($logFiles.Count) file(s); " + (($levels.GetEnumerator() | Sort-Object Name | ForEach-Object { "$($_.Name)=$($_.Value)" }) -join ' '))
if ($issues.Count -eq 0) {
    Say '  no WARN or ERROR records'
} else {
    foreach ($e in ($issues.GetEnumerator() | Sort-Object { $_.Value.n } -Descending)) {
        Say ('  {0,6}x  {1}' -f $e.Value.n, $e.Name)
        Say ("          first $($e.Value.first)  last $($e.Value.last)")
    }
}
$stderrFile = Join-Path $RunDir 'stderr.log'
if ((Test-Path $stderrFile) -and (Get-Item $stderrFile).Length -gt 0) {
    Say "  stderr.log is not empty ($((Get-Item $stderrFile).Length) bytes): look at it"
}
Say

# --- process samples -------------------------------------------------------
$samplesFile = Join-Path $RunDir 'samples.csv'
if (Test-Path $samplesFile) {
    $rows = @(Import-Csv $samplesFile | Where-Object alive -eq '1')
    if ($rows.Count -gt 0) {
        $t0 = [DateTimeOffset]::Parse($rows[0].time, $inv)
        $warm = @($rows | Where-Object { ([DateTimeOffset]::Parse($_.time, $inv) - $t0).TotalMinutes -ge $WarmupMinutes })
        if ($warm.Count -lt 2) { $warm = $rows }
        $a = $warm[0]; $z = $warm[-1]
        $hours = ([DateTimeOffset]::Parse($z.time, $inv) - [DateTimeOffset]::Parse($a.time, $inv)).TotalHours
        Say "Process: $($rows.Count) samples; from $($a.time) (after $WarmupMinutes min warm-up) to $($z.time)"
        Say ('  {0,-16} {1,10} {2,10} {3,10} {4,12}' -f '', 'start', 'end', 'peak', 'per hour')
        foreach ($col in 'working_set_mb', 'private_mb', 'handles', 'threads') {
            $peak = ($rows | Measure-Object -Property { [double]$_.$col } -Maximum).Maximum
            $rate = if ($hours -gt 0) { ([double]$z.$col - [double]$a.$col) / $hours } else { 0 }
            Say ('  {0,-16} {1,10} {2,10} {3,10} {4,12:+0.0;-0.0;0}' -f $col, $a.$col, $z.$col, $peak, $rate)
        }
        $cpu = if ($hours -gt 0) { ([double]$z.cpu_s - [double]$a.cpu_s) / ($hours * 3600) * 100 } else { 0 }
        Say ('  cpu: {0:F1}% of one core on average' -f $cpu)
    }
    $dead = @(Import-Csv $samplesFile | Where-Object alive -eq '0')
    if ($dead.Count -gt 0) { Say "  process gone at $($dead[0].time)" }
}

$summary = Join-Path $RunDir 'summary.txt'
$out | Set-Content $summary
$out | ForEach-Object { Write-Host $_ }
Write-Host "`n(written to $summary)"
