# Run on the Windows host. This uses the same local pipe as runner.exe.
[CmdletBinding()]
param(
    [switch]$Build,
    [string]$Image = 'runscaler-windows:local'
)

$ErrorActionPreference = 'Stop'
$engine = 'npipe:////./pipe/docker_engine'
function Invoke-LocalDocker {
    & docker.exe --host $engine @args
    if ($LASTEXITCODE -ne 0) { throw "Docker command failed with exit code $LASTEXITCODE" }
}

$server = Invoke-LocalDocker version --format '{{json .Server}}' | ConvertFrom-Json
if ($server.Os -ne 'windows' -or $server.Arch -ne 'amd64') {
    throw 'Switch Docker Desktop to Windows containers on an x64 host'
}
if ([version]$server.ApiVersion -lt [version]'1.49') { throw 'Docker Engine API 1.49 or newer is required' }
if ($Build) {
    Invoke-LocalDocker build --isolation=hyperv --memory=4g --tag $Image $PSScriptRoot
}

$id = Invoke-LocalDocker create --pull=never --isolation=hyperv --memory=4g --cpu-count=2 --user ContainerUser --entrypoint powershell.exe $Image -NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass -File C:\Test-Runner.ps1
if ($id -notmatch '^[a-f0-9]{64}$') { throw 'Docker did not return a container ID' }
try {
    $instance = (Invoke-LocalDocker inspect --type container $id | ConvertFrom-Json)[0]
    if ($instance.Id -ne $id -or $instance.HostConfig.Isolation -cne 'hyperv' -or
        $instance.Config.User -ne 'ContainerUser' -or $instance.HostConfig.Privileged -or
        $instance.Mounts -or $instance.HostConfig.Mounts -or $instance.HostConfig.Binds -or
        $instance.HostConfig.VolumesFrom -or $instance.Config.Volumes.PSObject.Properties.Name) {
        throw 'Refusing to start without confirmed Hyper-V isolation, ContainerUser and zero mounts'
    }
    Invoke-LocalDocker start --attach $id
    $code = Invoke-LocalDocker inspect --type container --format '{{.State.ExitCode}}' $id
    if ($code -ne '0') { throw "Smoke test failed with exit code $code" }
} finally {
    Invoke-LocalDocker rm --force --volumes $id | Out-Null
}
Write-Host 'Hyper-V smoke test passed. The test container was removed.'
