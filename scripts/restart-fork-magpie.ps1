<#
.SYNOPSIS
Replace the running Windows magpie with the newest fork release and restart it.

.DESCRIPTION
With no -SourceBinary, this reads the fork's latest.json, downloads the
Windows amd64 executable, checks its SHA-256 and GitHub build attestation,
and starts it with the arguments the running magpie used.

The command returns immediately. A hidden worker waits, stops the old
processes, backs up the installed executable, installs the new one, and
checks the gateway. If the new executable does not become healthy, the
worker restores the backup and starts the old version again.

.EXAMPLE
pwsh -NoProfile -ExecutionPolicy Bypass -File .\scripts\restart-fork-magpie.ps1

.EXAMPLE
pwsh -NoProfile -ExecutionPolicy Bypass -File .\scripts\restart-fork-magpie.ps1 `
  -SourceBinary .\dist\magpie-windows-amd64.exe
#>
[CmdletBinding()]
param(
    [string]$SourceBinary = '',
    [string]$Repository = 'jdfcc/magpie-lw',
    [string]$FeedUrl = 'https://github.com/jdfcc/magpie-lw/releases/latest/download/latest.json',
    [string]$Workflow = '.github/workflows/fork-release.yml',
    [string]$AssetName = 'magpie-windows-amd64.exe',
    [string]$TargetBinary = '',
    [string]$InstallDir = '',
    [string]$StartArguments = '',
    [int]$DelaySeconds = 3,
    [int]$StopTimeoutSeconds = 20,
    [int]$HealthTimeoutSeconds = 120,
    [int]$DownloadTimeoutSeconds = 900,
    [switch]$SkipAttestation,
    [switch]$NoRestart,
    [switch]$Worker
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$script:LogDir = Join-Path $env:LOCALAPPDATA 'magpie\logs'
$script:LogPath = Join-Path $script:LogDir 'fork-switch.log'

function Write-Log {
    param([string]$Message)
    $line = '{0:yyyy-MM-dd HH:mm:ss.fff} {1}' -f (Get-Date), $Message
    Add-Content -LiteralPath $script:LogPath -Value $line -Encoding utf8
    if (-not $Worker) {
        Write-Host $line
    }
}

function Resolve-FullPath {
    param([string]$Path)
    if ([string]::IsNullOrWhiteSpace($Path)) {
        return ''
    }
    return $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Path)
}

function ConvertTo-WindowsArgument {
    param([string]$Value)
    if ($null -eq $Value -or $Value.Length -eq 0) {
        return '""'
    }
    if ($Value -notmatch '[\s"]') {
        return $Value
    }
    $out = [System.Text.StringBuilder]::new()
    [void]$out.Append('"')
    $slashes = 0
    foreach ($ch in $Value.ToCharArray()) {
        if ($ch -eq '\') {
            $slashes++
            continue
        }
        if ($ch -eq '"') {
            [void]$out.Append('\', 2 * $slashes + 1)
            [void]$out.Append('"')
            $slashes = 0
            continue
        }
        if ($slashes -gt 0) {
            [void]$out.Append('\', $slashes)
            $slashes = 0
        }
        [void]$out.Append($ch)
    }
    if ($slashes -gt 0) {
        [void]$out.Append('\', 2 * $slashes)
    }
    [void]$out.Append('"')
    return $out.ToString()
}

function Get-CommandArguments {
    param(
        [string]$CommandLine,
        [string]$ExecutablePath
    )
    if ([string]::IsNullOrWhiteSpace($CommandLine)) {
        return ''
    }
    $line = $CommandLine.TrimStart()
    if ($line.StartsWith('"')) {
        $end = $line.IndexOf('"', 1)
        if ($end -ge 0) {
            return $line.Substring($end + 1).TrimStart()
        }
    }
    if (-not [string]::IsNullOrWhiteSpace($ExecutablePath) -and
        $line.StartsWith($ExecutablePath, [System.StringComparison]::OrdinalIgnoreCase)) {
        return $line.Substring($ExecutablePath.Length).TrimStart()
    }
    $match = [regex]::Match($line, '^(?:"[^"]+"|\S+)(?:\s+(.*))?$')
    if ($match.Success) {
        return [string]$match.Groups[1].Value
    }
    return ''
}

function Get-MagpieProcesses {
    $query = "SELECT ProcessId, ParentProcessId, Name, ExecutablePath, CommandLine FROM Win32_Process WHERE Name = 'magpie.exe' OR Name = 'magpie-bun.exe'"
    return @(Get-CimInstance Win32_Process -Query $query -ErrorAction Stop)
}

function Get-ExactTargetProcesses {
    param([string]$Path)
    return @(Get-CimInstance Win32_Process -ErrorAction Stop | Where-Object {
        if ($_.Name -ine 'magpie.exe' -and $_.Name -ine 'magpie-bun.exe') {
            return $false
        }
        $exe = $_.ExecutablePath
        if ([string]::IsNullOrWhiteSpace($exe)) {
            $proc = Get-Process -Id $_.ProcessId -ErrorAction SilentlyContinue
            if ($proc) {
                $exe = $proc.Path
            }
        }
        return -not [string]::IsNullOrWhiteSpace($exe) -and
            $exe.Equals($Path, [System.StringComparison]::OrdinalIgnoreCase)
    })
}

function Get-ProcessTree {
    param(
        [string]$TargetPath,
        [int[]]$RootIds
    )
    $all = @(Get-CimInstance Win32_Process -ErrorAction Stop)
    $children = @{}
    foreach ($proc in $all) {
        $parent = [int]$proc.ParentProcessId
        if (-not $children.ContainsKey($parent)) {
            $children[$parent] = [System.Collections.Generic.List[object]]::new()
        }
        $children[$parent].Add($proc)
    }

    $found = @{}
    $queue = [System.Collections.Generic.Queue[int]]::new()
    foreach ($proc in $all) {
        if ($proc.Name -ieq 'magpie.exe' -or $proc.Name -ieq 'magpie-bun.exe') {
            $exe = $proc.ExecutablePath
            if (-not [string]::IsNullOrWhiteSpace($exe) -and
                $exe.Equals($TargetPath, [System.StringComparison]::OrdinalIgnoreCase)) {
                $found[[int]$proc.ProcessId] = $proc
                $queue.Enqueue([int]$proc.ProcessId)
            }
        }
    }
    foreach ($id in @($RootIds)) {
        $proc = $all | Where-Object { [int]$_.ProcessId -eq $id } | Select-Object -First 1
        if ($proc -and $proc.Name -match '^magpie.*\.exe$') {
            $found[$id] = $proc
            $queue.Enqueue($id)
        }
    }

    while ($queue.Count -gt 0) {
        $parent = $queue.Dequeue()
        if (-not $children.ContainsKey($parent)) {
            continue
        }
        foreach ($child in $children[$parent]) {
            $id = [int]$child.ProcessId
            $name = [string]$child.Name
            if ($name -notmatch '^magpie.*\.exe$') {
                continue
            }
            if (-not $found.ContainsKey($id)) {
                $found[$id] = $child
                $queue.Enqueue($id)
            }
        }
    }
    return @($found.Values | Sort-Object ProcessId -Unique)
}

function Get-GatewayConfig {
    $path = Join-Path $env:USERPROFILE '.config\magpie\gateway.json'
    if (-not (Test-Path -LiteralPath $path)) {
        return $null
    }
    try {
        return Get-Content -LiteralPath $path -Raw | ConvertFrom-Json
    } catch {
        return $null
    }
}

function Get-GatewayBase {
    $cfg = Get-GatewayConfig
    $addr = if ($cfg -and $cfg.addr) { [string]$cfg.addr } else { '127.0.0.1:3425' }
    if ($addr.StartsWith(':')) {
        $addr = '127.0.0.1' + $addr
    } elseif ($addr.StartsWith('0.0.0.0:')) {
        $addr = '127.0.0.1:' + $addr.Substring('0.0.0.0:'.Length)
    }
    return 'http://' + $addr
}

function Test-Gateway {
    param(
        [int]$ExpectedPid = 0,
        [string]$ExpectedVersion = ''
    )
    try {
        $response = Invoke-WebRequest -UseBasicParsing -Uri ((Get-GatewayBase) + '/') -TimeoutSec 2
        if ($response.StatusCode -lt 200 -or $response.StatusCode -ge 500) {
            return $false
        }
    } catch {
        return $false
    }
    $cfg = Get-GatewayConfig
    if (-not $cfg) {
        return $false
    }
    if ($ExpectedPid -gt 0 -and [int]$cfg.pid -ne $ExpectedPid) {
        return $false
    }
    if (-not [string]::IsNullOrWhiteSpace($ExpectedVersion) -and
        [string]$cfg.version -ne $ExpectedVersion) {
        return $false
    }
    return $true
}

function Wait-Gateway {
    param(
        [int]$TimeoutSeconds,
        [int]$ExpectedPid = 0,
        [string]$ExpectedVersion = '',
        [System.Diagnostics.Process]$Process
    )
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if ($Process) {
            $Process.Refresh()
            if ($Process.HasExited) {
                return $false
            }
        }
        if (Test-Gateway -ExpectedPid $ExpectedPid -ExpectedVersion $ExpectedVersion) {
            return $true
        }
        Start-Sleep -Milliseconds 500
    }
    return $false
}

function Get-BinaryVersion {
    param([string]$Path)
    $output = (& $Path version 2>&1 | Out-String)
    if ($LASTEXITCODE -ne 0) {
        throw "could not read the version of $Path (exit $LASTEXITCODE): $($output.Trim())"
    }
    $match = [regex]::Match($output, 'magpie\s+(?<version>[0-9A-Za-z][0-9A-Za-z.+-]*)')
    if (-not $match.Success) {
        throw "could not read the version of $Path from: $($output.Trim())"
    }
    return $match.Groups['version'].Value
}

function Assert-ReleasedVersion {
    param(
        [string]$Version,
        [string]$Path
    )
    if ($Version -notmatch '^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$' -or
        $Version -match '(?:^|-)dirty$' -or
        $Version -match '^\d+\.\d+\.\d+-\d+-g[0-9a-f]+') {
        throw "$Path reports version '$Version', which is built from source and cannot self-update; install a published fork release"
    }
}

function Get-ReleaseBinary {
    param([string]$DownloadDir)
    Write-Log "reading fork update feed: $FeedUrl"
    $release = Invoke-RestMethod -Uri $FeedUrl -TimeoutSec 60
    $version = [string]$release.version
    if ($version -notmatch '^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$') {
        throw "fork update feed has no release version: '$version'"
    }
    $prop = $release.assets.PSObject.Properties[$AssetName]
    if (-not $prop) {
        throw "fork release $version has no $AssetName asset"
    }
    $asset = $prop.Value
    if (-not $asset.url -or -not $asset.sha256) {
        throw "fork release $version does not describe $AssetName completely"
    }

    $path = Join-Path $DownloadDir $AssetName
    Write-Log "downloading $AssetName for $version"
    $curl = Get-Command curl.exe -ErrorAction SilentlyContinue
    for ($attempt = 1; $attempt -le 3; $attempt++) {
        try {
            Remove-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
            $downloaded = $false
            if ($curl) {
                $curlArgs = @(
                    '--fail', '--location', '--silent', '--show-error',
                    '--retry', '2', '--retry-delay', '2',
                    '--connect-timeout', '30',
                    '--max-time', [string]$DownloadTimeoutSeconds,
                    '--output', $path,
                    [string]$asset.url
                )
                $curlOutput = (& $curl.Source @curlArgs 2>&1 | Out-String)
                if ($LASTEXITCODE -eq 0 -and (Test-Path -LiteralPath $path)) {
                    $downloaded = $true
                } else {
                    Write-Log "curl download attempt $attempt failed (exit $LASTEXITCODE): $($curlOutput.Trim())"
                }
            }
            if (-not $downloaded) {
                Invoke-WebRequest -UseBasicParsing -Uri ([string]$asset.url) -OutFile $path -TimeoutSec $DownloadTimeoutSeconds
            }
            break
        } catch {
            if ($attempt -eq 3) {
                throw "download failed after 3 attempts: $($_.Exception.Message)"
            }
            Write-Log "download attempt $attempt failed: $($_.Exception.Message); retrying"
            Start-Sleep -Seconds 2
        }
    }

    $info = Get-Item -LiteralPath $path
    if ($asset.size -and [int64]$asset.size -ne $info.Length) {
        throw "$AssetName is $($info.Length) bytes, expected $($asset.size)"
    }
    $hash = (Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash.ToLowerInvariant()
    $want = ([string]$asset.sha256).ToLowerInvariant()
    if ($hash -ne $want) {
        throw "$AssetName SHA-256 is $hash, expected $want"
    }
    Unblock-File -LiteralPath $path -ErrorAction SilentlyContinue

    if (-not $SkipAttestation) {
        $gh = Get-Command gh.exe -ErrorAction SilentlyContinue
        if (-not $gh) {
            $gh = Get-Command gh -ErrorAction SilentlyContinue
        }
        if (-not $gh) {
            throw "GitHub CLI (gh) is required to verify the release attestation; install gh or pass -SkipAttestation"
        }
        $signer = $Repository.TrimEnd('/') + '/' + $Workflow.TrimStart('/')
        Write-Log "verifying GitHub build attestation for $AssetName"
        $verifyArgs = @(
            'attestation', 'verify', $path,
            '--repo', $Repository,
            '--signer-workflow', $signer,
            '--source-ref', 'refs/heads/main',
            '--deny-self-hosted-runners'
        )
        $verifyOutput = (& $gh.Source @verifyArgs 2>&1 | Out-String)
        if ($LASTEXITCODE -ne 0) {
            throw "GitHub build attestation verification failed: $($verifyOutput.Trim())"
        }
    } else {
        Write-Log "skipping GitHub build attestation verification (-SkipAttestation)"
    }

    $actualVersion = Get-BinaryVersion -Path $path
    if ($actualVersion -ne $version) {
        throw "$AssetName reports version $actualVersion, but the feed says $version"
    }
    Assert-ReleasedVersion -Version $actualVersion -Path $path
    return [pscustomobject]@{
        Path    = $path
        Version = $actualVersion
        SHA256  = $hash
    }
}

function Resolve-SourceBinary {
    param([string]$Path)
    $info = Get-Item -LiteralPath $Path
    if ($info.Length -lt 50MB) {
        throw "source binary is too small: $($info.Length) bytes"
    }
    $hash = (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
    $version = Get-BinaryVersion -Path $Path
    Assert-ReleasedVersion -Version $version -Path $Path
    return [pscustomobject]@{
        Path    = (Resolve-FullPath $Path)
        Version = $version
        SHA256  = $hash
    }
}

function Find-RunningTarget {
    $candidates = @()
    foreach ($proc in @(Get-MagpieProcesses)) {
        if ($proc.Name -ine 'magpie.exe' -or [string]::IsNullOrWhiteSpace($proc.ExecutablePath)) {
            continue
        }
        $argsText = Get-CommandArguments -CommandLine ([string]$proc.CommandLine) -ExecutablePath ([string]$proc.ExecutablePath)
        if ($argsText -eq '' -or $argsText -match '^(gui|tray|serve|panel|magpie:)(?:\s|$)') {
            $candidates += [pscustomobject]@{
                Path    = [string]$proc.ExecutablePath
                Args    = $argsText
                Process = $proc
            }
        }
    }
    $distinct = @($candidates | Group-Object Path)
    if ($distinct.Count -eq 0) {
        return $null
    }
    if ($distinct.Count -gt 1) {
        $paths = ($distinct | ForEach-Object { $_.Name }) -join ', '
        throw "more than one magpie app is running ($paths); pass -TargetBinary"
    }
    $preferred = $candidates | Where-Object { $_.Args -match '^(gui|tray|serve|panel)(?:\s|$)' } | Select-Object -First 1
    if (-not $preferred) {
        $preferred = $candidates[0]
    }
    return $preferred
}

function Stop-TargetProcesses {
    param(
        [string]$Path,
        [int[]]$RootIds
    )
    $snapshot = @(Get-ProcessTree -TargetPath $Path -RootIds $RootIds)
    if ($snapshot.Count -eq 0) {
        return
    }
    Write-Log "stopping $($snapshot.Count) magpie process(es): $((@($snapshot | ForEach-Object { [int]$_.ProcessId })) -join ',')"

    foreach ($id in @($RootIds)) {
        $proc = Get-Process -Id $id -ErrorAction SilentlyContinue
        if ($proc -and $proc.MainWindowHandle -ne [IntPtr]::Zero) {
            [void]$proc.CloseMainWindow()
        }
    }

    $grace = [Math]::Min(5, [Math]::Max(1, $StopTimeoutSeconds))
    $deadline = (Get-Date).AddSeconds($grace)
    while ((Get-Date) -lt $deadline) {
        $left = @(Get-ProcessTree -TargetPath $Path -RootIds $RootIds)
        if ($left.Count -eq 0) {
            Write-Log "old magpie closed cleanly"
            return
        }
        Start-Sleep -Milliseconds 250
    }

    foreach ($proc in $snapshot) {
        Stop-Process -Id ([int]$proc.ProcessId) -Force -ErrorAction SilentlyContinue
    }
    $deadline = (Get-Date).AddSeconds($StopTimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        $left = @(Get-ProcessTree -TargetPath $Path -RootIds $RootIds)
        if ($left.Count -eq 0) {
            return
        }
        foreach ($proc in $left) {
            Stop-Process -Id ([int]$proc.ProcessId) -Force -ErrorAction SilentlyContinue
        }
        Start-Sleep -Milliseconds 250
    }
    $left = @(Get-ProcessTree -TargetPath $Path -RootIds $RootIds)
    if ($left.Count -gt 0) {
        throw "magpie processes did not exit: $((@($left | ForEach-Object { [int]$_.ProcessId })) -join ',')"
    }
}

function Start-MagpieProcess {
    param(
        [string]$Path,
        [string]$Arguments,
        [string]$WorkingDirectory
    )
    if ([string]::IsNullOrWhiteSpace($Arguments)) {
        return Start-Process -FilePath $Path -WorkingDirectory $WorkingDirectory -PassThru
    }
    return Start-Process -FilePath $Path -ArgumentList $Arguments -WorkingDirectory $WorkingDirectory -PassThru
}

function Install-Binary {
    param(
        [string]$Source,
        [string]$SourceSHA256,
        [string]$Target,
        [string]$WorkingDirectory
    )
    if (-not (Test-Path -LiteralPath $WorkingDirectory)) {
        New-Item -ItemType Directory -Path $WorkingDirectory -Force | Out-Null
    }
    $targetExists = Test-Path -LiteralPath $Target
    $sameContent = $targetExists -and
        ((Get-FileHash -LiteralPath $Target -Algorithm SHA256).Hash.ToLowerInvariant() -eq $SourceSHA256)

    $stamp = Get-Date -Format 'yyyyMMdd-HHmmss-fff'
    $backup = ''
    if ($targetExists) {
        $backup = Join-Path $WorkingDirectory "magpie.before-fork-switch.$stamp.exe"
        if ($sameContent) {
            Copy-Item -LiteralPath $Target -Destination $backup -Force
            Write-Log "installed binary already matches $SourceSHA256; keeping backup $backup"
            return [pscustomobject]@{
                Backup      = $backup
                OldSHA256   = $SourceSHA256
                Installed   = $false
                SameContent = $true
            }
        }
        Move-Item -LiteralPath $Target -Destination $backup -Force
        Write-Log "backed up the old binary to $backup"
    }

    $oldHash = if ($backup) {
        (Get-FileHash -LiteralPath $backup -Algorithm SHA256).Hash.ToLowerInvariant()
    } else {
        ''
    }
    $temp = Join-Path $WorkingDirectory ".magpie-install-$([guid]::NewGuid().ToString('N')).tmp"
    try {
        Copy-Item -LiteralPath $Source -Destination $temp -Force
        $tempHash = (Get-FileHash -LiteralPath $temp -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($tempHash -ne $SourceSHA256) {
            throw "staged binary SHA-256 is $tempHash, expected $SourceSHA256"
        }
        Move-Item -LiteralPath $temp -Destination $Target -Force
        $installedHash = (Get-FileHash -LiteralPath $Target -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($installedHash -ne $SourceSHA256) {
            throw "installed binary SHA-256 is $installedHash, expected $SourceSHA256"
        }
        Write-Log "installed $Target with SHA-256 $SourceSHA256"
    } catch {
        Remove-Item -LiteralPath $temp -Force -ErrorAction SilentlyContinue
        if (-not (Test-Path -LiteralPath $Target) -and $backup -and (Test-Path -LiteralPath $backup)) {
            Move-Item -LiteralPath $backup -Destination $Target -Force
            Write-Log "restored the old binary after install failure"
        }
        throw
    }
    return [pscustomobject]@{
        Backup      = $backup
        OldSHA256   = $oldHash
        Installed   = $true
        SameContent = $false
    }
}

if (-not $Worker) {
    New-Item -ItemType Directory -Path $script:LogDir -Force | Out-Null
    $pwsh = Join-Path $PSHOME 'pwsh.exe'
    if (-not (Test-Path -LiteralPath $pwsh)) {
        $found = Get-Command pwsh.exe -ErrorAction SilentlyContinue
        if (-not $found) {
            throw 'PowerShell 7 (pwsh.exe) is required'
        }
        $pwsh = $found.Source
    }

    $workerArgs = @(
        '-NoProfile',
        '-ExecutionPolicy', 'Bypass',
        '-File', $PSCommandPath,
        '-Worker',
        '-Repository', $Repository,
        '-FeedUrl', $FeedUrl,
        '-Workflow', $Workflow,
        '-AssetName', $AssetName,
        '-DelaySeconds', [string]$DelaySeconds,
        '-StopTimeoutSeconds', [string]$StopTimeoutSeconds,
        '-HealthTimeoutSeconds', [string]$HealthTimeoutSeconds,
        '-DownloadTimeoutSeconds', [string]$DownloadTimeoutSeconds
    )
    if ($SourceBinary) {
        $sourceFull = Resolve-FullPath $SourceBinary
        if (-not (Test-Path -LiteralPath $sourceFull -PathType Leaf)) {
            throw "source binary not found: $sourceFull"
        }
        $workerArgs += @('-SourceBinary', $sourceFull)
    }
    if ($TargetBinary) {
        $workerArgs += @('-TargetBinary', (Resolve-FullPath $TargetBinary))
    }
    if ($InstallDir) {
        $workerArgs += @('-InstallDir', (Resolve-FullPath $InstallDir))
    }
    if ($StartArguments -ne '') {
        $workerArgs += @('-StartArguments', $StartArguments)
    }
    if ($SkipAttestation) {
        $workerArgs += '-SkipAttestation'
    }
    if ($NoRestart) {
        $workerArgs += '-NoRestart'
    }

    $argLine = ($workerArgs | ForEach-Object { ConvertTo-WindowsArgument ([string]$_) }) -join ' '
    $workerOut = Join-Path $script:LogDir 'fork-switch.worker.out.log'
    $workerErr = Join-Path $script:LogDir 'fork-switch.worker.err.log'
    $workerProc = Start-Process -FilePath $pwsh `
        -ArgumentList $argLine `
        -WindowStyle Hidden `
        -RedirectStandardOutput $workerOut `
        -RedirectStandardError $workerErr `
        -PassThru
    Write-Log "detached restart worker started: pid=$($workerProc.Id) target=$(if ($TargetBinary) { $TargetBinary } else { 'auto-detected' })"
    Write-Log "worker log: $script:LogPath"
    exit 0
}

New-Item -ItemType Directory -Path $script:LogDir -Force | Out-Null
$lockPath = Join-Path $script:LogDir 'fork-switch.lock'
$lockStream = $null
$downloadDir = ''

try {
    try {
        $lockStream = [System.IO.File]::Open(
            $lockPath,
            [System.IO.FileMode]::OpenOrCreate,
            [System.IO.FileAccess]::ReadWrite,
            [System.IO.FileShare]::None
        )
    } catch {
        Write-Log 'another fork switch worker is already running'
        exit 2
    }

    Write-Log "worker pid=$PID waiting ${DelaySeconds}s before stopping magpie"
    Start-Sleep -Seconds $DelaySeconds

    if ($TargetBinary) {
        $target = Resolve-FullPath $TargetBinary
        $workingDir = if ($InstallDir) { Resolve-FullPath $InstallDir } else { Split-Path -Parent $target }
    } elseif ($InstallDir) {
        $workingDir = Resolve-FullPath $InstallDir
        $target = Join-Path $workingDir 'magpie.exe'
    } else {
        $running = Find-RunningTarget
        if (-not $running) {
            throw 'magpie is not running; pass -TargetBinary or -InstallDir'
        }
        $target = Resolve-FullPath $running.Path
        $workingDir = Split-Path -Parent $target
    }
    if (-not $workingDir) {
        $workingDir = Split-Path -Parent $target
    }

    $targetProcesses = @(Get-ExactTargetProcesses -Path $target)
    $rootIds = @($targetProcesses | ForEach-Object { [int]$_.ProcessId })
    $rootMain = $targetProcesses |
        Where-Object {
            $argsText = Get-CommandArguments -CommandLine ([string]$_.CommandLine) -ExecutablePath ([string]$_.ExecutablePath)
            $_.Name -ieq 'magpie.exe' -and
                ($argsText -eq '' -or $argsText -match '^(gui|tray|serve|panel|magpie:)(?:\s|$)')
        } |
        Select-Object -First 1
    $oldArgs = if ($rootMain) {
        Get-CommandArguments -CommandLine ([string]$rootMain.CommandLine) -ExecutablePath ([string]$rootMain.ExecutablePath)
    } else {
        ''
    }
    $launchArgs = if ($StartArguments -ne '') {
        $StartArguments
    } elseif ($rootMain) {
        $oldArgs
    } else {
        'tray'
    }
    $gatewayBefore = Get-GatewayConfig
    $oldVersion = if ($gatewayBefore -and $gatewayBefore.version) {
        [string]$gatewayBefore.version
    } else {
        ''
    }
    if (-not $oldVersion -and (Test-Path -LiteralPath $target)) {
        try {
            $oldVersion = Get-BinaryVersion -Path $target
        } catch {
            $oldVersion = ''
        }
    }
    Write-Log "target=$target running=$($rootIds -join ',') version=$oldVersion args='$oldArgs'"

    if ($SourceBinary) {
        $source = Resolve-SourceBinary -Path (Resolve-FullPath $SourceBinary)
    } else {
        $downloadDir = Join-Path $env:TEMP ("magpie-fork-switch-" + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $downloadDir -Force | Out-Null
        $source = Get-ReleaseBinary -DownloadDir $downloadDir
    }
    Write-Log "source version=$($source.Version) sha256=$($source.SHA256)"

    Stop-TargetProcesses -Path $target -RootIds $rootIds
    $install = Install-Binary -Source $source.Path -SourceSHA256 $source.SHA256 -Target $target -WorkingDirectory $workingDir

    if ($NoRestart) {
        Write-Log 'new binary installed; -NoRestart leaves magpie stopped'
        exit 0
    }

    Write-Log "starting $target $launchArgs"
    $started = Start-MagpieProcess -Path $target -Arguments $launchArgs -WorkingDirectory $workingDir
    $healthy = Wait-Gateway -TimeoutSeconds $HealthTimeoutSeconds -ExpectedPid $started.Id -ExpectedVersion $source.Version -Process $started
    if ($healthy) {
        Write-Log "switch complete: pid=$($started.Id) version=$($source.Version) gateway=$(Get-GatewayBase)"
        exit 0
    }

    Write-Log "new magpie did not become healthy within ${HealthTimeoutSeconds}s; rolling back"
    Stop-TargetProcesses -Path $target -RootIds @($started.Id)
    if (-not $install.Backup -or -not (Test-Path -LiteralPath $install.Backup)) {
        throw "new magpie failed to start and no backup is available"
    }
    $failed = Join-Path $workingDir ("magpie.failed-fork-switch." + (Get-Date -Format 'yyyyMMdd-HHmmss') + '.exe')
    if (Test-Path -LiteralPath $target) {
        Move-Item -LiteralPath $target -Destination $failed -Force
    }
    Move-Item -LiteralPath $install.Backup -Destination $target -Force
    $restoredHash = (Get-FileHash -LiteralPath $target -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($restoredHash -ne $install.OldSHA256) {
        throw "rollback hash mismatch: $restoredHash != $($install.OldSHA256)"
    }
    Write-Log "restored old binary (failed new binary kept at $failed)"
    $rollbackArgs = if ($oldArgs -ne '' -or $rootMain) { $oldArgs } else { 'tray' }
    $restored = Start-MagpieProcess -Path $target -Arguments $rollbackArgs -WorkingDirectory $workingDir
    $rollbackHealthy = Wait-Gateway -TimeoutSeconds $HealthTimeoutSeconds -ExpectedPid $restored.Id -ExpectedVersion $oldVersion -Process $restored
    if (-not $rollbackHealthy) {
        throw "new magpie failed to start and the restored old version did not become healthy"
    }
    throw "new magpie did not become healthy; restored old version pid=$($restored.Id)"
} catch {
    Write-Log "switch failed: $($_.Exception.Message)"
    exit 1
} finally {
    if ($lockStream) {
        $lockStream.Dispose()
    }
    if ($downloadDir -and (Test-Path -LiteralPath $downloadDir)) {
        Remove-Item -LiteralPath $downloadDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
