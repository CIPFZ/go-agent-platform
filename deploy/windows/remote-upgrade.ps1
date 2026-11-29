# Invoked by deploy/mac-deploy.py. Windows PowerShell 5.1; existing installs only.
# The worker runs under Task Scheduler, outside vm-agent's process/job tree.
[CmdletBinding()]
param(
    [ValidateSet('Inspect', 'Schedule', 'Run', 'ScheduleRollback', 'RunRollback')]
    [string]$Mode = 'Inspect'
)
. (Join-Path $PSScriptRoot 'common.ps1')
$ProgressPreference = 'SilentlyContinue'
$manifest = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'manifest.json') -Raw | ConvertFrom-Json
$taskName = 'vm-agent'
$workerName = 'vm-agent-upgrade-' + $manifest.id
$statusFile = Join-Path $PSScriptRoot 'status.json'
$snapshotFile = Join-Path $PSScriptRoot 'snapshot.clixml'
$commitFile = Join-Path $PSScriptRoot 'commit.json'
$utf8 = New-Object Text.UTF8Encoding $false

function Save-Status([string]$State, [string]$Message) {
    $json = @{ state = $State; message = $Message; version = $manifest.version;
        at = [DateTime]::UtcNow.ToString('o') } | ConvertTo-Json -Compress
    [IO.File]::WriteAllText(($statusFile + '.tmp'), $json, $utf8)
    Move-Item -LiteralPath ($statusFile + '.tmp') -Destination $statusFile -Force
}

function Hash([string]$Path) { (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant() }
function Config-Fingerprint {
    # Values (including the token) never leave this machine.
    $entries = @(Get-ChildItem -LiteralPath $script:ConfigDir -File -Recurse | Sort-Object FullName |
        ForEach-Object { $_.FullName + ':' + (Hash $_.FullName) })
    $entries -join "`n"
}
function Resolve-Sid([string]$User) {
    if ($User -match '^S-1-') { return $User }
    (New-Object Security.Principal.NTAccount($User)).Translate([Security.Principal.SecurityIdentifier]).Value
}
function Existing-Task {
    $task = Get-ScheduledTask -TaskPath '\' -TaskName $taskName
    if (@($task.Actions).Count -ne 1 -or
        $task.Actions[0].Execute.Trim('"') -ine (Join-Path $script:Current 'vm-agent.exe')) {
        throw 'Existing task must execute current\vm-agent.exe; refusing an unknown installation layout.'
    }
    if ((Resolve-Sid $task.Principal.UserId) -ne [Security.Principal.WindowsIdentity]::GetCurrent().User.Value) {
        throw 'Agent task belongs to a different user.'
    }
    if ([string]$task.Principal.LogonType -notin @('Interactive', 'InteractiveToken')) {
        throw 'Agent task must use the logged-on desktop user.'
    }
    if ([string]$task.State -eq 'Disabled') { throw 'Agent task is disabled.' }
    $task
}
function Auth-Token {
    $configured = Get-Content -LiteralPath $script:ArgsFile -Raw
    if ($configured -notmatch '(?m)(?:^|\s)-auth-token-file\s+(?:"([^"]+)"|(\S+))') {
        throw 'Existing configuration must have -auth-token-file.'
    }
    $path = $Matches[1]
    if (-not $path) { $path = $Matches[2] }
    if (-not [IO.Path]::IsPathRooted($path)) { $path = Join-Path $script:Root $path }
    $token = [IO.File]::ReadAllText($path).Trim()
    if (-not $token) { throw 'Existing token file is empty.' }
    $token
}
function Local-Request([string]$Path, [bool]$Authenticated = $true) {
    $request = [Net.HttpWebRequest]::Create(('http://127.0.0.1:{0}{1}' -f $manifest.port, $Path))
    $request.Proxy = $null
    $request.AllowAutoRedirect = $false
    $request.Timeout = 5000
    $request.ReadWriteTimeout = 5000
    if ($Authenticated) { $request.Headers['Authorization'] = 'Bearer ' + (Auth-Token) }
    $response = $null
    try { $response = $request.GetResponse() }
    catch [Net.WebException] {
        if (-not $_.Exception.Response) { throw }
        $response = $_.Exception.Response
    }
    try {
        $stream = New-Object IO.MemoryStream
        try {
            $response.GetResponseStream().CopyTo($stream)
            @{ code = [int]$response.StatusCode; version = [string]$response.Headers['X-Agent-Version'];
                body = $stream.ToArray() }
        } finally { $stream.Dispose() }
    } finally { $response.Close() }
}
function Local-Json([string]$Path) {
    $r = Local-Request $Path
    if ($r.code -ne 200) { throw "Local API check failed: $Path HTTP $($r.code)" }
    $data = [Text.Encoding]::UTF8.GetString($r.body) | ConvertFrom-Json
    if (-not $data.ok) { throw "Local API rejected: $Path" }
    $data.result
}
function Assert-Idle {
    if (@((Local-Json '/v1/remote/sessions').sessions).Count -gt 0) { throw 'Remote desktop is occupied. Release it before upgrading.' }
    if (@((Local-Json '/v1/exec/jobs').jobs | Where-Object { $_.status -eq 'running' }).Count -gt 0) {
        throw 'Background jobs are running. Wait for them to finish before upgrading.'
    }
    if (@((Local-Json '/v1/record/list').sessions | Where-Object { $_.status -in @('recording', 'stopping', 'starting') }).Count -gt 0) {
        throw 'A recording is active. Stop it before upgrading.'
    }
}
function Assert-Health([string]$Version, [bool]$CheckPage = $false) {
    $r = Local-Request '/v1/probe'
    if ($r.code -ne 200 -or $r.version -cne $Version) { throw "Local version/auth check failed; expected $Version" }
    $data = [Text.Encoding]::UTF8.GetString($r.body) | ConvertFrom-Json
    if (-not $data.ok -or $data.result.version -cne $Version) { throw 'Probe body does not match version.' }
    if ($CheckPage) {
        $page = Local-Request '/remote/' $false
        $sha = [Security.Cryptography.SHA256]::Create()
        try { $digest = ([BitConverter]::ToString($sha.ComputeHash($page.body))).Replace('-', '').ToLowerInvariant() }
        finally { $sha.Dispose() }
        if ($page.code -ne 200 -or $digest -cne $manifest.page_sha256) { throw 'Remote page does not match the built source.' }
    }
}
function Wait-Health([string]$Version, [bool]$CheckPage = $false) {
    $deadline = [DateTime]::UtcNow.AddSeconds(60)
    do {
        try { Assert-Health $Version $CheckPage; return } catch { $last = $_.Exception.Message }
        Start-Sleep -Seconds 2
    } while ([DateTime]::UtcNow -lt $deadline)
    throw $last
}
function Replace-Binary([string]$Source, [string]$Destination, [string]$ExpectedHash) {
    # Stage on the destination volume, then atomically replace the executable.
    # Keep the existing physical path and its ACL; no firewall changes needed.
    $temporary = $Destination + '.upgrade-' + $manifest.id
    $swapBackup = $Destination + '.replaced-' + $manifest.id
    Copy-Item -LiteralPath $Source -Destination $temporary -Force
    if ((Hash $temporary) -cne $ExpectedHash) { throw 'Staged binary hash mismatch.' }
    for ($attempt = 1; ; $attempt++) {
        try {
            [IO.File]::Replace($temporary, $Destination, $swapBackup)
            break
        } catch {
            if ($attempt -ge 20) { throw }
            Start-Sleep -Milliseconds 500
        }
    }
    Remove-Item -LiteralPath $swapBackup -Force -ErrorAction SilentlyContinue
    if ((Hash $Destination) -cne $ExpectedHash) { throw 'Replaced binary hash mismatch.' }
}
function Assert-ReplacementSupported([string]$Directory) {
    # Exercise both replacement and restore on disposable files on the actual
    # destination volume, before stopping any process or touching the live exe.
    $checkRoot = Join-Path $Directory ('upgrade-check-' + $manifest.id)
    New-Item -ItemType Directory -Path $checkRoot | Out-Null
    try {
        $oldFile = Join-Path $checkRoot 'old.bin'
        $newFile = Join-Path $checkRoot 'new.bin'
        $liveFile = Join-Path $checkRoot 'live.bin'
        [IO.File]::WriteAllText($oldFile, 'old deployment test', $utf8)
        [IO.File]::WriteAllText($newFile, 'new deployment test', $utf8)
        Copy-Item -LiteralPath $oldFile -Destination $liveFile
        Replace-Binary $newFile $liveFile (Hash $newFile)
        Replace-Binary $oldFile $liveFile (Hash $oldFile)
    } finally { Remove-Item -LiteralPath $checkRoot -Recurse -Force }
}
function Assert-RollbackBackup($Snapshot, [bool]$CheckCurrentHash = $true) {
    if ($Snapshot.strategy -ne 'in_place') { throw 'Unsupported rollback snapshot strategy.' }
    if ((Hash $Snapshot.backup) -cne $Snapshot.old_sha256) { throw 'Rollback backup has changed.' }
    if ((Get-JunctionTarget $script:Current) -ine $Snapshot.current) { throw 'Current path changed since this deployment.' }
    if ($CheckCurrentHash) {
        $hash = Hash (Join-Path $Snapshot.current 'vm-agent.exe')
        if ($hash -cne $manifest.files.'vm-agent.exe' -and $hash -cne $Snapshot.old_sha256) {
            throw 'Current binary belongs to another deployment; refusing stale rollback.'
        }
    }
}
function Restore-Install($Snapshot, [bool]$CheckCurrentHash = $true) {
    Assert-RollbackBackup $Snapshot $CheckCurrentHash
    Stop-Agent -TaskName $taskName
    $destination = Join-Path $Snapshot.current 'vm-agent.exe'
    if ((Hash $destination) -cne $Snapshot.old_sha256) { Replace-Binary $Snapshot.backup $destination $Snapshot.old_sha256 }
    Start-ScheduledTask -TaskPath '\' -TaskName $taskName
    Wait-Health $manifest.old_version
}
function Assert-Files {
    if ($manifest.version -notmatch '^[A-Za-z0-9._+-]+$' -or $manifest.id -notmatch '^[a-f0-9]{12}$') { throw 'Invalid deployment identity.' }
    foreach ($file in $manifest.files.PSObject.Properties) {
        if ($file.Name -notin @('vm-agent.exe', 'common.ps1', 'remote-upgrade.ps1')) { throw 'Unexpected bundle file.' }
        if ((Hash (Join-Path $PSScriptRoot $file.Name)) -cne $file.Value) { throw "Hash mismatch: $($file.Name)" }
    }
    foreach ($name in @('common.ps1', 'remote-upgrade.ps1')) {
        $tokens = $null; $errors = $null
        $null = [Management.Automation.Language.Parser]::ParseFile((Join-Path $PSScriptRoot $name), [ref]$tokens, [ref]$errors)
        if ($errors.Count -gt 0) { throw "PowerShell parse errors in $name : $errors" }
    }
}

if ($Mode -in @('Inspect', 'Schedule', 'ScheduleRollback')) {
  try {
    Assert-Files
    $task = Existing-Task
    $old = Get-JunctionTarget $script:Current
    if (-not $old -or -not (Test-Path -LiteralPath (Join-Path $old 'vm-agent.exe'))) { throw 'Current release is missing.' }
    if (@(Get-ScheduledTask -TaskName 'vm-agent-upgrade-*' -ErrorAction SilentlyContinue | Where-Object { [string]$_.State -eq 'Running' }).Count -gt 0) {
        throw 'Another deployment worker is still running.'
    }
    if ($Mode -eq 'ScheduleRollback') {
        $snapshot = Import-Clixml -LiteralPath $snapshotFile
        Assert-RollbackBackup $snapshot
        if ((Hash (Join-Path $old 'vm-agent.exe')) -cne $manifest.files.'vm-agent.exe') { throw 'New binary is not current.' }
    } else {
        Assert-Health $manifest.old_version
        if (Test-Path -LiteralPath $snapshotFile) { throw 'This bundle was already started. Check its status first.' }
        Assert-ReplacementSupported $old
    }
    Assert-Idle
    if ($Mode -eq 'Inspect') {
        Save-Status 'ready' 'Preflight passed. Existing executable path and firewall rules will be preserved.'
        @{ current = $old; run_level = [string]$task.Principal.RunLevel; task = $taskName; ready = $true; strategy = 'in_place' } | ConvertTo-Json -Compress
        exit 0
    }
    $runMode = 'Run'
    if ($Mode -eq 'ScheduleRollback') { $runMode = 'RunRollback' }
    $action = New-ScheduledTaskAction -Execute (Join-Path $PSHOME 'powershell.exe') `
        -Argument ('-NoProfile -NonInteractive -ExecutionPolicy Bypass -File "{0}" -Mode {1}' -f $PSCommandPath, $runMode) `
        -WorkingDirectory $PSScriptRoot
    $principal = New-ScheduledTaskPrincipal -UserId $task.Principal.UserId -LogonType Interactive -RunLevel $task.Principal.RunLevel
    $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
        -ExecutionTimeLimit (New-TimeSpan -Minutes 15) -MultipleInstances IgnoreNew
    Register-ScheduledTask -TaskPath '\' -TaskName $workerName -Action $action -Principal $principal -Settings $settings -Force | Out-Null
    Save-Status 'scheduled' $runMode
    Start-ScheduledTask -TaskPath '\' -TaskName $workerName
    @{ scheduled = $true; worker = $workerName } | ConvertTo-Json -Compress
    exit 0
  } catch {
    # Rollback preflight failure must not erase a prior committed status.
    if ($Mode -ne 'ScheduleRollback') { Save-Status 'preflight_failed' $_.Exception.Message }
    [Console]::Error.WriteLine($_.Exception.Message)
    exit 1
  }
}

# No mutation of the live installation happens until the independent worker.
Start-Sleep -Seconds 8
$lock = $null; $snapshot = $null; $serviceTouched = $false
try {
    $lock = [IO.File]::Open((Join-Path $script:Root 'remote-upgrade.lock'), [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
    Assert-Files
    $null = Existing-Task
    if ($Mode -eq 'RunRollback') {
        # Also usable directly from a Windows terminal when the HTTP service
        # is down. If reachable, still refuse to interrupt active work.
        $reachable = $false
        try { $null = Local-Json '/v1/probe'; $reachable = $true } catch { }
        if ($reachable) { Assert-Idle }
        $snapshot = Import-Clixml -LiteralPath $snapshotFile
        Assert-RollbackBackup $snapshot
        Save-Status 'rolling_back' 'Restoring the verified backup at the original executable path.'
        Restore-Install $snapshot
        Save-Status 'rolled_back' 'Previous release is serving; configuration and agent task were preserved.'
    } else {
        Assert-Idle
        Assert-Health $manifest.old_version
        $old = Get-JunctionTarget $script:Current
        $backup = Join-Path $PSScriptRoot 'previous-vm-agent.exe'
        $snapshot = @{ strategy = 'in_place'; backup = $backup; current = $old; previous = Get-JunctionTarget $script:Previous;
            old_sha256 = Hash (Join-Path $old 'vm-agent.exe'); config = Config-Fingerprint;
            task_xml = Export-ScheduledTask -TaskPath '\' -TaskName $taskName }
        if (Test-Path -LiteralPath $backup) { throw 'Backup already exists; refusing to overwrite recovery data.' }
        Copy-Item -LiteralPath (Join-Path $old 'vm-agent.exe') -Destination $backup
        if ((Hash $backup) -cne $snapshot.old_sha256) { throw 'Backup hash mismatch; live binary was not changed.' }
        $snapshot | Export-Clixml -LiteralPath $snapshotFile
        Save-Status 'installing' 'Replacing the binary at its existing path; firewall, task, config and junctions stay unchanged.'
        $serviceTouched = $true
        Stop-Agent -TaskName $taskName
        Replace-Binary (Join-Path $PSScriptRoot 'vm-agent.exe') (Join-Path $old 'vm-agent.exe') $manifest.files.'vm-agent.exe'
        Start-ScheduledTask -TaskPath '\' -TaskName $taskName
        Wait-Health $manifest.version $true
        if ((Local-Request '/v1/probe' $false).code -ne 401) { throw 'Unauthenticated request was not rejected.' }
        if ((Config-Fingerprint) -cne $snapshot.config) { throw 'Configuration changed during deployment.' }
        if ((Export-ScheduledTask -TaskPath '\' -TaskName $taskName) -cne $snapshot.task_xml) { throw 'Agent scheduled task changed during deployment.' }
        if ((Get-JunctionTarget $script:Current) -ine $snapshot.current -or (Get-JunctionTarget $script:Previous) -ine $snapshot.previous) { throw 'Release junctions changed during deployment.' }
        Save-Status 'awaiting_commit' 'Local checks passed. Waiting up to 180 seconds for Mac connectivity verification.'
        $deadline = [DateTime]::UtcNow.AddSeconds(180)
        $confirmed = $false
        do {
            if (Test-Path -LiteralPath $commitFile) {
                $commit = Get-Content -LiteralPath $commitFile -Raw | ConvertFrom-Json
                if ($commit.id -ceq $manifest.id -and $commit.version -ceq $manifest.version) { $confirmed = $true; break }
                throw 'Invalid deployment confirmation.'
            }
            Start-Sleep -Seconds 2
        } while ([DateTime]::UtcNow -lt $deadline)
        if (-not $confirmed) { throw 'Mac confirmation not received; rolling back to preserve connectivity.' }
        Assert-Health $manifest.version $true
        Save-Status 'committed' 'Upgrade complete. Version, authentication, page, configuration and scheduled task checks passed.'
    }
} catch {
    $failure = $_.Exception.Message
    if ($Mode -eq 'Run' -and $snapshot -and $serviceTouched) {
        try {
            Save-Status 'rolling_back' $failure
            Restore-Install $snapshot $false
            Save-Status 'rolled_back' $failure
        } catch { Save-Status 'rollback_failed' ($failure + ' | rollback: ' + $_.Exception.Message) }
    } else { Save-Status 'failed' $failure }
    exit 1
} finally {
    if ($lock) { $lock.Dispose() }
    # The status and snapshot files remain for diagnostics and manual rollback.
    Unregister-ScheduledTask -TaskPath '\' -TaskName $workerName -Confirm:$false -ErrorAction SilentlyContinue
}
