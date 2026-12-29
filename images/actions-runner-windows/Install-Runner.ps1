# Runs only in the build container. Do not pass GitHub credentials to this step.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
Add-Type -AssemblyName System.IO.Compression.FileSystem

function Install-VerifiedZip {
    param([string]$Url, [string]$Sha256, [string]$Destination)
    $archive = Join-Path $env:TEMP ([guid]::NewGuid().ToString() + '.zip')
    try {
        Invoke-WebRequest -UseBasicParsing -Uri $Url -OutFile $archive
        if ((Get-FileHash -Algorithm SHA256 -LiteralPath $archive).Hash -ne $Sha256) {
            throw "SHA-256 mismatch for $Url"
        }
        [IO.Compression.ZipFile]::ExtractToDirectory($archive, $Destination)
    } finally {
        if (Test-Path -LiteralPath $archive) { Remove-Item -LiteralPath $archive }
    }
}

Install-VerifiedZip 'https://github.com/actions/runner/releases/download/v2.339.1/actions-runner-win-x64-2.339.1.zip' 'f9db00513c1fd98332b2a58c3a4ddc9598074e90f729f465c71a3057048ec54d' 'C:\actions-runner'
Install-VerifiedZip 'https://github.com/git-for-windows/git/releases/download/v2.56.1.windows.2/MinGit-2.56.1.2-64-bit.zip' 'e9a9cad9be796c049d2bf709aadb728d85615011675b8e0c67548bda66f30d28' 'C:\MinGit'

$path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
[Environment]::SetEnvironmentVariable('Path', "C:\MinGit\cmd;$path", 'Machine')
# The listener writes JIT settings, logs, tools and per-job state under its root.
# Windows builds cannot always resolve ContainerUser by name. Use its SID.
icacls.exe C:\actions-runner /grant '*S-1-5-93-2-2:(OI)(CI)M'
if ($LASTEXITCODE -ne 0) { throw 'Could not grant ContainerUser access to the runner directory' }
