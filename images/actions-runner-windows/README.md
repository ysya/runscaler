# Windows x64 runner preview

[English](README.md) · [繁體中文](README.zh-TW.md)

Run the manager in a Windows console. Each job gets a fresh Hyper-V isolated Windows container running as `ContainerUser`. Start with a trusted private repository on a dedicated development or test machine.

## Prepare the host

Use Windows 11 Pro or Enterprise x64 with hardware virtualization, Hyper-V and Containers enabled. Switch Docker Desktop to Windows containers. The manager requires the local Docker engine named pipe and API 1.49 or newer. Check [Microsoft's host requirements](https://learn.microsoft.com/en-us/virtualization/windowscontainers/deploy-containers/system-requirements) and [image terms](https://learn.microsoft.com/en-us/virtualization/windowscontainers/images-eula) for your use.

Build the preview from the repository root with `make windows-preview` on Linux or macOS. Extract `dist/runner-windows-amd64-preview.zip` on Windows. The ZIP contains a build recipe. The first build downloads several GB. From source on Windows, you can instead run `go build -trimpath -o .\runner.exe .\cmd\runner` at the repository root and place the resulting executable beside this README.

## Check the image without a GitHub token

Open PowerShell in the extracted folder. Run the following commands after reviewing the scripts.

```powershell
.\runner.exe version
.\Test-HyperV.ps1 -Build
```

The script builds `runscaler-windows:local` with Hyper-V isolation. It checks the container configuration before starting, tests workspace writes, the runner binary, bundled Node.js, Git and MSBuild, then removes the test container. Omit `-Build` to check the existing image. If the engine reports an unexpected isolation mode, fix the Docker host before continuing.

## Connect one scale set

Copy the example and replace the URL with your organization or repository. Use a fresh scale set name. The example limits the host to one runner with two virtual CPUs and 4096 MiB.

```powershell
if (!(Test-Path .\config.toml)) { Copy-Item .\config.example.toml .\config.toml }
notepad.exe .\config.toml
```

Use a new PowerShell session. The example prompts for a [GitHub PAT with runner management permissions](https://github.com/ysya/runscaler/blob/main/docs/configuration.md#github-credentials-and-pat-permissions). Only the manager receives the PAT. The job container receives a one-time JIT configuration. The preflight checks GitHub access and the local image.

```powershell
$env:RUNNER_TOKEN = [Net.NetworkCredential]::new('', (Read-Host 'GitHub token' -AsSecureString)).Password
try {
    .\runner.exe validate --config .\config.toml --preflight
    if ($LASTEXITCODE -ne 0) { throw 'Preflight failed' }
    .\runner.exe run --config .\config.toml
} finally {
    Remove-Item Env:\RUNNER_TOKEN -ErrorAction SilentlyContinue
}
```

In a second console, run `.\runner.exe status --config .\config.toml`. Press Ctrl+C in the manager console to stop. Keep the console open until cleanup finishes.

## Verify two jobs

Add this manual workflow to a test repository with access to the runner group. Run it twice, sequentially. Both jobs should report `ContainerUser` and start without the marker file. After each job, `docker ps -a --filter label=runscaler.windows-hyperv=true` should show no remaining runner when the pool is idle.

```yaml
name: Windows runner check
on: workflow_dispatch
permissions:
  contents: read
jobs:
  check:
    runs-on: windows-hyperv
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
      - shell: powershell
        run: |
          $marker = 'C:\actions-runner\previous-job.txt'
          if (Test-Path $marker) { throw 'Found files from a previous job' }
          Set-Content $marker $env:GITHUB_RUN_ID
          whoami.exe
          git.exe --version
          MSBuild.exe -nologo -version
```

## Preview limits

- The manager requires `platform = "windows/amd64"`, `isolation = "hyperv"` and no Docker daemon access. It rejects process isolation, host pipes, shared workspaces and volumes, DinD and custom cache receivers. It skips daemon-wide cleanup. After a restart it removes only containers with both Runscaler ownership labels.
- The image uses Server Core LTSC 2022 and .NET Framework build tools. Use Windows PowerShell steps. Install any other build tools into a trusted image. Interactive desktops, service containers and Docker container actions are outside this preview.
- The Windows manager logs to the console. Service installation, file diagnostics, automatic manager updates and cache maintenance commands are unavailable. Rebuild the local image when updating the pinned runner, Git or base image. The manager never pulls a missing Windows image automatically.
- Protect access to the host Docker engine. Administrators and other engine clients can inspect container environment variables. Restrict network access to sensitive services separately and keep secrets out of `docker.env`.
