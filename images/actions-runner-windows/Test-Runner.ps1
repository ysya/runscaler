# Executed as ContainerUser in a disposable container, without registration.
$ErrorActionPreference = 'Stop'
if ([Security.Principal.WindowsIdentity]::GetCurrent().User.Value -ne 'S-1-5-93-2-2') {
    throw 'Expected ContainerUser'
}
if ($env:ACTIONS_RUNNER_INPUT_JITCONFIG -or $env:RUNNER_TOKEN) { throw 'Unexpected credentials in smoke test' }
$null = New-Item -Path 'C:\actions-runner\_work' -ItemType Directory -Force
Set-Content -Path 'C:\actions-runner\_work\write-test.txt' -Value 'ok'

& 'C:\actions-runner\bin\Runner.Listener.exe' --version
if ($LASTEXITCODE -ne 0) { throw 'Runner.Listener failed' }
& 'C:\actions-runner\externals\node24\bin\node.exe' --version
if ($LASTEXITCODE -ne 0) { throw 'Runner Node.js runtime failed' }
git.exe --version
if ($LASTEXITCODE -ne 0) { throw 'Git failed' }
MSBuild.exe -nologo -version
if ($LASTEXITCODE -ne 0) { throw 'MSBuild failed' }
