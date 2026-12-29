# escape=`
# Windows Server Core LTSC 2022 with .NET Framework build tools.
FROM mcr.microsoft.com/dotnet/framework/sdk:4.8.1-windowsservercore-ltsc2022@sha256:411ad182d32d0112a8ba8139bdb12aa0b97424d5083b4f6444e56ef06a94e6f3

USER ContainerAdministrator
COPY Install-Runner.ps1 C:/Install-Runner.ps1
RUN powershell.exe -NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass -File C:\Install-Runner.ps1

WORKDIR C:/actions-runner
COPY Test-Runner.ps1 C:/Test-Runner.ps1
USER ContainerUser
ENTRYPOINT ["C:\\actions-runner\\bin\\Runner.Listener.exe"]
CMD ["run"]
