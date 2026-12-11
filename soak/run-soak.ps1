#Requires -Version 7.0
<#
.SYNOPSIS
    Runs bento-ads for a fixed time and records how it held up: the soak test.
.DESCRIPTION
    Builds bento-ads from the current commit into a new run directory (so the
    binary under test can't change mid-run), then runs it with the soak config
    and env file:
      data.jsonl     stdout: every record the pipeline produced
      bento-ads.log  Bento's log (rotated alongside), at the config's level
      stderr.log     anything written outside the logger (a panic, say)
      samples.csv    one row a minute: alive, memory, handles, threads, CPU,
                     data and log sizes
      run.json       what ran: version, commit, config, env file, start/end,
                     exit code
    The machine is kept awake for the run (not the display). At the end, or
    on Ctrl+C, bento-ads is stopped and soak/analyze-soak.ps1 summarises the
    run directory.
.PARAMETER Hours
    How long to run. Default 24.
.PARAMETER Config
    Bento config. Default example/config-induction-bender-01-soak.yaml.
.PARAMETER EnvFile
    Bento env file. Default .env.induction-bender-01.
.PARAMETER OutRoot
    Parent of the run directory. Default $env:LOCALAPPDATA\bento-ads\soak.
.PARAMETER InstanceId
    service.instance.id in Grafana. Default induction-bender-01-soak.
.PARAMETER SampleSeconds
    Seconds between samples. Default 60.
.PARAMETER AllowOthers
    Run even if bento-ads is already running here (another soak, say). The
    config must not need the same HTTP port: set http.enabled false.
.EXAMPLE
    pwsh soak/run-soak.ps1
.EXAMPLE
    pwsh soak/run-soak.ps1 -Hours 0.1    # six-minute dry run
#>
[CmdletBinding()]
param(
    [double]$Hours = 24,
    [string]$Config = 'example/config-induction-bender-01-soak.yaml',
    [string]$EnvFile = '.env.induction-bender-01',
    [string]$OutRoot = (Join-Path $env:LOCALAPPDATA 'bento-ads\soak'),
    [string]$InstanceId = 'induction-bender-01-soak',
    [int]$SampleSeconds = 60,
    [switch]$AllowOthers
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
Push-Location $repo
try {
    foreach ($f in $Config, $EnvFile) {
        if (-not (Test-Path $f)) { throw "not found: $f" }
    }
    $others = @(Get-Process bento-ads -ErrorAction SilentlyContinue)
    if ($others.Count -gt 0 -and -not $AllowOthers) {
        throw "bento-ads is already running here (pid(s) $($others.Id -join ', ')); stop it first, so the soak is the only client, or pass -AllowOthers"
    }

    $stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
    $runDir = Join-Path $OutRoot $stamp
    New-Item -ItemType Directory -Path $runDir -Force | Out-Null
    Write-Host "run directory: $runDir"

    # Build as deploy/deploy.ps1 does, so the binary under test is the one a
    # deploy of this commit would ship. Its --version names the commit (from
    # Go's build info); a dirty tree is noted, not refused.
    $exe = Join-Path $runDir 'bento-ads.exe'
    $commit = (git rev-parse HEAD).Trim()
    $dirty = [bool](git status --porcelain --untracked-files=no)
    Write-Host "building $commit$(if ($dirty) { ' (dirty tree)' })..."
    $env:GOOS = 'windows'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
    try {
        go build -trimpath -o $exe ./cmd/bento-ads
        if ($LASTEXITCODE -ne 0) { throw "go build failed (exit $LASTEXITCODE)" }
    } finally {
        Remove-Item Env:\GOOS, Env:\GOARCH, Env:\CGO_ENABLED -ErrorAction SilentlyContinue
    }
    $version = (& $exe --version).Trim()
    Write-Host "built: $version"

    $configFull = (Resolve-Path $Config).Path
    $envFull = (Resolve-Path $EnvFile).Path
    Copy-Item $configFull (Join-Path $runDir 'config.yaml')   # what ran, as it was

    $env:SOAK_LOG_FILE = Join-Path $runDir 'bento-ads.log'
    $env:SOAK_INSTANCE_ID = $InstanceId

    $run = [ordered]@{
        version    = $version
        commit     = $commit
        dirty      = $dirty
        config     = $configFull
        env_file   = $envFull
        instance   = $InstanceId
        hours      = $Hours
        started    = (Get-Date).ToString('o')
        ended      = $null
        end_reason = $null
        exit_code  = $null
    }
    $runJson = Join-Path $runDir 'run.json'
    $run | ConvertTo-Json | Set-Content $runJson

    # Keep the machine awake (ES_CONTINUOUS | ES_SYSTEM_REQUIRED) until reset.
    Add-Type -Namespace Soak -Name Power -MemberDefinition '[DllImport("kernel32.dll")] public static extern uint SetThreadExecutionState(uint esFlags);'
    [void][Soak.Power]::SetThreadExecutionState([uint32]'0x80000001')

    $dataFile = Join-Path $runDir 'data.jsonl'
    $stderrFile = Join-Path $runDir 'stderr.log'
    $proc = Start-Process -FilePath $exe -ArgumentList @('-c', $configFull, '-e', $envFull) `
        -RedirectStandardOutput $dataFile -RedirectStandardError $stderrFile `
        -WorkingDirectory $runDir -NoNewWindow -PassThru
    Write-Host "bento-ads pid $($proc.Id), running for $Hours h until $((Get-Date).AddHours($Hours).ToString('ddd HH:mm')). Ctrl+C ends it early."

    $samplesFile = Join-Path $runDir 'samples.csv'
    'time,alive,working_set_mb,private_mb,handles,threads,cpu_s,data_mb,log_mb' | Set-Content $samplesFile
    $deadline = (Get-Date).AddHours($Hours)
    $run.end_reason = 'interrupted'
    try {
        while ($true) {
            $proc.Refresh()
            $alive = -not $proc.HasExited
            $logMb = (Get-ChildItem -Path $runDir -Filter 'bento-ads*.log*' | Measure-Object Length -Sum).Sum / 1MB
            $dataMb = if (Test-Path $dataFile) { (Get-Item $dataFile).Length / 1MB } else { 0 }
            if ($alive) {
                $row = '{0},1,{1:F1},{2:F1},{3},{4},{5:F1},{6:F1},{7:F1}' -f (Get-Date).ToString('o'),
                    ($proc.WorkingSet64 / 1MB), ($proc.PrivateMemorySize64 / 1MB), $proc.HandleCount,
                    $proc.Threads.Count, $proc.TotalProcessorTime.TotalSeconds, $dataMb, $logMb
            } else {
                $row = '{0},0,,,,,,{1:F1},{2:F1}' -f (Get-Date).ToString('o'), $dataMb, $logMb
            }
            Add-Content $samplesFile $row
            if (-not $alive) {
                $run.end_reason = 'bento-ads exited on its own'
                Write-Warning "bento-ads exited on its own (exit $($proc.ExitCode)); see $stderrFile and the log"
                break
            }
            if ((Get-Date) -ge $deadline) { $run.end_reason = 'completed'; break }
            Start-Sleep -Seconds $SampleSeconds
        }
    } finally {
        if (-not $proc.HasExited) {
            Stop-Process -Id $proc.Id
            $proc.WaitForExit(10000) | Out-Null
        }
        [void][Soak.Power]::SetThreadExecutionState([uint32]'0x80000000')
        $run.ended = (Get-Date).ToString('o')
        $run.exit_code = if ($proc.HasExited) { $proc.ExitCode } else { $null }
        $run | ConvertTo-Json | Set-Content $runJson
        Write-Host "ended: $($run.end_reason)"
    }

    & (Join-Path $PSScriptRoot 'analyze-soak.ps1') -RunDir $runDir
} finally {
    Pop-Location
}
