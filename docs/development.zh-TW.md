# 開發

[English](development.md) | [繁體中文](development.zh-TW.md)

本文件為 [英文版](development.md) 的繁體中文版本；若內容有差異，以英文版為準。

<a id="building"></a>

## 建置

```bash
# Current platform
make build

# All platforms (linux/amd64, linux/arm64, darwin/amd64, darwin/arm64)
make all
```

## 公開文件與本機紀錄

`docs/` 只放預計公開的文件。Agent prompt、實作計畫與設計草稿放在已忽略追蹤的
`prompts/`；主機專屬驗收紀錄、私有儲存庫連結、設定與日誌放在已忽略追蹤的
`operator-notes/`。兩個資料夾的內容都不可加入 commit 或 PR 描述。

推送前應檢查 staged diff，並執行 `bash scripts/check-public-tree.sh`；CI 也會執行
同一項路徑檢查。`.gitignore` 不會停止追蹤已納入 Git 的檔案；須先將它們移出
公開目錄，再移除追蹤中的原檔。

<a id="architecture"></a>

## 架構

建構於 GitHub Actions Runner 規模集的官方 Go 用戶端函式庫 [actions/scaleset](https://github.com/actions/scaleset) 之上。

主要元件：

```
cmd/runner/          CLI entry point and commands (run, init, validate, status, doctor, cache, logs, service, update, scaleset, version)
internal/
  config/            Configuration management with Viper (flags + TOML) and logger setup
  layout/            Default config/log/state paths per identity (FHS, XDG, Apple)
  pathtrust/         "Only root can modify this path" checks
  lock/              Machine-wide process and destructive-maintenance lock
  provider/          InstanceProvider + Docker/Tart implementations
  controller/        ScaleSetController and the listener MessageHandler; instance lifecycle, readiness and retries
  capacity/          Host-wide concurrent-runner broker shared by all scale sets
  backoff/           Exponential backoff with jitter for startup retries
  cachestore/        CacheStore abstraction over reclaimable Docker/Tart storage
  diskguard/         Disk-pressure guard reclaiming through cache stores by tier
  bytesize/          Size and threshold parsing for disk settings
  diagnostics/       Failure reports written beside the log file
  metrics/           Per-scale-set job counters and runtime status snapshots
  health/            Health check HTTP server (/healthz, /readyz)
  versioncheck/      GitHub releases API client for update notifications and in-place binary updates
```

runner 程序是**管理者**。每個已設定的 runner 規模集各有一個 `ScaleSetController`，負責將 GitHub 所需的 runner 數量與工作事件轉換成 `InstanceProvider` 生命週期操作：

- **`DockerProvider`** — 透過 Docker API 管理 runner 容器執行個體
- **`TartProvider`** — 透過 Tart CLI 管理 VM 執行個體（複製 → 執行 → 執行命令 → 停止 → 刪除）

每個 listener session 會把訊息交給 `MessageHandler`，由它實作上游的 `listener.Scaler` 介面：先認領訊息提供的工作，再把工作開始、工作完成與所需 runner 數量交給 controller。listener 只在 handler 成功處理後才確認訊息，因此工作認領失敗的訊息會重新送達，不會遺失。controller 的處理函式：

- `HandleDesiredRunnerCount` — 擴增 runner 以符合工作需求
- `HandleJobStarted` — 將 runner 標記為忙碌
- `HandleJobCompleted` — 移除已完成工作的 runner

<a id="testing"></a>

## 測試

```bash
go test -race ./...
```

大多數測試只需要 Go。少數測試會連到真實的後端，沒有用環境變數指定就會跳過，例如 Docker 工作區測試的 `RUNSCALER_TEST_DOCKER_SOCKET`。

<a id="tart-tests"></a>

### Tart 測試

Tart provider 有三個層級的測試：

- **程序內。** 命令由測試裡的 mock 回應。涵蓋 provider 的邏輯，任何環境都能執行。
- **真實行程。** `internal/provider/tart_process_test.go` 把一個替身 `tart` shell script 放進 `PATH`，讓 provider 啟動、終止並等待真實的行程。這些測試會在 CI 的 Linux 與 macOS 上執行，能抓到 `tart run` 行程存活時間方面的錯誤。
- **真實 VM。** `internal/provider` 與 `internal/controller` 裡的 `TestTartIntegration_` 測試會用真正的 `tart` 開啟 VM。沒有設定 `RUNSCALER_TEST_TART_IMAGE` 就會跳過。

第三個層級沒有任何 CI 會執行。Tart 需要 Apple silicon，而 GitHub 代管的 Apple silicon runner 無法在自己裡面再執行 VM。請在會改動 runscaler 呼叫 `tart` 方式的版本發佈前，以及 Tart 升級之後，手動執行。

需要一台裝有 Tart 的 Apple silicon Mac、主機的兩個 macOS VM 名額都空著，而且沒有 runscaler 正在使用同一個 Tart home。先準備一次基礎映像檔：

```bash
scripts/prepare-tart-test-image.sh ghcr.io/cirruslabs/macos-sequoia-base:latest
```

這個 script 會把映像檔複製成名為 `runscaler-test-base` 的本機 VM、在裡面安裝 Actions runner 的替身、將它關機，並印出需要 export 的變數。替身會印出 runner 的就緒訊息，並讓一個 `Runner.Listener` 行程持續存活，所以測試不會向 GitHub 註冊任何東西。接著：

```bash
export RUNSCALER_TEST_TART_IMAGE=runscaler-test-base
go test -p 1 ./internal/provider ./internal/controller -run TestTartIntegration_ -count=1 -v -timeout 20m
```

`-p 1` 讓兩個 package 依序執行。兩者都會自己開 VM，而 macOS host 同時只能跑兩台，並行執行會互相搶。

| 變數 | 意義 |
| --- | --- |
| `RUNSCALER_TEST_TART_IMAGE` | 準備好的本機 VM。未設定時跳過測試。 |
| `RUNSCALER_TEST_TART_HOME` | 存放它的 Tart home。預設為 `~/.tart`。測試不會讀取 `TART_HOME`。 |
| `RUNSCALER_TEST_TART_RUNNER_DIR` | 替身 runner 在 guest 裡的位置。預設為 script 在帳號是 `admin` 的映像檔中使用的路徑。 |

測試會用和 runner VM 相同的方式命名 VM，結束時會刪除它們。如果執行過程被中斷，`tart list` 會顯示殘留的 VM，下一次在同一個 Tart home 啟動 runscaler 時也會把它們清掉。
