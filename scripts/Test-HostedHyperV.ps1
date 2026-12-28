# Probe a stock Nano Server container on a disposable GitHub-hosted VM.
# A missing hypervisor is an explicit skip. Any other error fails the check.
param([Parameter(Mandatory)][string]$Image)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
# Feature reporting is diagnostic. The container start is authoritative.
try {
    $role = (Get-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V).State
} catch {
    $role = 'unknown'
}
Write-Host "Hyper-V feature state: $role"

function Report-StartupFailure([string]$Message) {
    if ($Message -notmatch '(?i)0x80370102|0xc0351000|0xc0370102|required feature is not installed|hypervisor is not running|hyper-v (is not|isn.t) (installed|enabled|available)|hyper-v isolation is not supported') {
        throw $Message
    }
    Write-Host $Message
    Write-Host "::warning::Hosted VM cannot start a Hyper-V container. The isolated runner test was skipped."
    'available=false' >> $env:GITHUB_OUTPUT
    "Hyper-V container startup unavailable (feature state $role). The isolated runner smoke test did not run." >> $env:GITHUB_STEP_SUMMARY
}

$result = docker.exe create --pull=never --isolation=hyperv --user ContainerUser --entrypoint cmd.exe $Image /d /c ver 2>&1
if ($LASTEXITCODE) {
    Report-StartupFailure ($result -join ' ')
    exit 0
}
$id = $result | Where-Object { $_ -match '^[0-9a-f]{64}$' }
if (!$id -or $id.Count -ne 1) { throw 'Expected one new container ID' }
try {
    $instance = (docker.exe inspect --type container $id | ConvertFrom-Json)[0]
    if ($LASTEXITCODE -or $instance.Id -ne $id -or $instance.HostConfig.Isolation -cne 'hyperv' -or
        $instance.Config.User -ne 'ContainerUser' -or $instance.Mounts -or $instance.HostConfig.Privileged) {
        throw 'Refusing to start an unverified Hyper-V probe'
    }
    $result = docker.exe start --attach $id 2>&1
    if ($LASTEXITCODE) {
        Report-StartupFailure ($result -join ' ')
        return
    }
    $result
    $code = docker.exe inspect --type container --format '{{.State.ExitCode}}' $id
    if ($LASTEXITCODE -or $code -ne '0') { throw "Unexpected container exit code $code" }
} finally {
    docker.exe rm --force --volumes $id | Out-Null
    if ($LASTEXITCODE) { throw 'Failed to remove the probe container' }
}

'available=true' >> $env:GITHUB_OUTPUT
'Nano Server started and exited successfully with Hyper-V isolation.' >> $env:GITHUB_STEP_SUMMARY
