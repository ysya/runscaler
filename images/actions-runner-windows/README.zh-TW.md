# Windows x64 Runner 預覽版

[English](README.md) · [繁體中文](README.zh-TW.md)

在 Windows 主機的終端機執行管理程式。每個工作會取得一個全新的 Hyper-V 隔離 Windows 容器，以 `ContainerUser` 執行。第一次請用專用的開發或測試主機，搭配可信任的私有儲存庫。

## 準備主機

使用 Windows 11 Pro 或 Enterprise x64，啟用硬體虛擬化、Hyper-V 和「容器」功能，並將 Docker Desktop 切換到 Windows containers。管理程式透過本機 Docker 引擎的具名管道連線，要求 API 1.49 以上。請依使用情境核對 [Microsoft 主機需求](https://learn.microsoft.com/en-us/virtualization/windowscontainers/deploy-containers/system-requirements)和[映像使用條款](https://learn.microsoft.com/en-us/virtualization/windowscontainers/images-eula)。

在 Linux 或 macOS 的專案根目錄執行 `make windows-preview`，再將 `dist/runner-windows-amd64-preview.zip` 解壓縮到 Windows。壓縮檔內含映像建置檔，第一次建置需下載數 GB。若直接在 Windows 從原始碼建置，可在專案根目錄執行 `go build -trimpath -o .\runner.exe .\cmd\runner`，再將執行檔放到本說明檔所在的目錄。

## 先在本機測試，不需要 GitHub 權杖

在解壓縮後的資料夾開啟 PowerShell，檢視腳本後執行下列指令。

```powershell
.\runner.exe version
.\Test-HyperV.ps1 -Build
```

腳本會用 Hyper-V 隔離建置 `runscaler-windows:local`，啟動前檢查容器設定，再測試工作目錄寫入權限、Runner、內附的 Node.js、Git 和 MSBuild。測試完成後會移除測試容器。已有映像時，省略 `-Build` 即可重測。若引擎回報其他隔離模式，請先修正 Docker 主機設定。

## 連線到一個規模集

複製範例，把 URL 改成你的組織或儲存庫，並使用尚未被其他管理程式使用的規模集名稱。範例限制整台主機同時只執行一個 Runner，配給 2 個虛擬 CPU 和 4096 MiB 記憶體。

```powershell
if (!(Test-Path .\config.toml)) { Copy-Item .\config.example.toml .\config.toml }
notepad.exe .\config.toml
```

開啟新的 PowerShell 工作階段。以下指令會提示輸入[具備 Runner 管理權限的 GitHub PAT](https://github.com/ysya/runscaler/blob/main/docs/configuration.zh-TW.md#github-credentials-and-pat-permissions)。PAT 只供主機上的管理程式使用，工作容器會收到單次註冊用的 JIT 設定。預檢會確認 GitHub 存取權和本機映像。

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

可在另一個終端機執行 `.\runner.exe status --config .\config.toml`。按 Ctrl+C 可停止管理程式，請等候清理完成再關閉終端機。

## 連續驗證兩個工作

把以下手動工作流程加入可使用此 Runner 群組的測試儲存庫。第一次結束後再執行第二次。兩次都應以 `ContainerUser` 執行，且啟動時都找不到前次留下的檔案。每次工作結束且沒有其他工作時，`docker ps -a --filter label=runscaler.windows-hyperv=true` 應該看不到殘留的 Runner。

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

## 預覽版限制

- 必須設定 `platform = "windows/amd64"` 和 `isolation = "hyperv"`，並關閉工作容器對 Docker 引擎的存取。程式會拒絕處理程序隔離、主機管道、共用工作目錄和磁碟區、DinD 及自訂快取端點。管理程式不會清理整台 Docker 主機，重啟時只會回收具有兩個 Runscaler 專屬標記的容器。
- 映像以 Server Core LTSC 2022 為基底，包含 .NET Framework 建置工具。請使用 Windows PowerShell 步驟。需要額外工具時，請將其安裝在可信任的映像內。此預覽版不支援互動桌面、服務容器或 Docker 容器動作。
- 管理程式只輸出終端機日誌，暫不提供 Windows 服務安裝、檔案診斷、自動更新管理程式或快取維護指令。更新鎖定的 Runner、Git 或基底映像版本後，請重新建置本機映像。找不到本機 Windows 映像時，管理程式會停止，不會自動下載。
- 請限制主機 Docker 引擎的存取權。有管理權限或能操作引擎的使用者可以讀取容器環境變數。請另行限制容器連往敏感服務的網路權限，並避免將機密放入 `docker.env`。
