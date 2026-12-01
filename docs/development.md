# Development

[English](development.md) | [繁體中文](development.zh-TW.md)

## Building

```bash
# Current platform
make build

# All platforms (linux/amd64, linux/arm64, darwin/amd64, darwin/arm64)
make all
```

## Public docs and local notes

`docs/` contains material intended for the public repository. Keep agent
prompts, implementation plans, and draft designs in the ignored `prompts/`
directory. Keep host-specific acceptance runs, private repository links,
configurations, and logs in the ignored `operator-notes/` directory. Neither
directory belongs in a commit or a PR description.

Before pushing, review the staged diff and run `bash scripts/check-public-tree.sh`.
CI runs the same path check. `.gitignore` does not remove files already tracked
by Git; move those files out of the public tree and remove their tracked copies.

## Architecture

Built on top of [actions/scaleset](https://github.com/actions/scaleset), the official Go client library for GitHub Actions Runner Scale Sets.

Key components:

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

The runner process is the **manager**. Each configured scale set owns one
`ScaleSetController`, which translates GitHub's desired-runner/job events into
an `InstanceProvider` lifecycle:

- **`DockerProvider`** — manages runner container instances via Docker API
- **`TartProvider`** — manages VM instances via Tart CLI (clone → run → exec → stop → delete)

Each listener session passes its messages to a `MessageHandler`, which
implements the upstream `listener.Scaler` interface. It acquires the jobs a
message offers, then hands job starts, job completions and the desired runner
count to the controller. The listener acknowledges a message only after the
handler succeeds, so a message whose jobs could not be acquired is delivered
again instead of lost. The controller's handlers:

- `HandleDesiredRunnerCount` — Scales up runners to match job demand
- `HandleJobStarted` — Marks runners as busy
- `HandleJobCompleted` — Removes finished runners

## Testing

```bash
go test -race ./...
```

Most tests need nothing but Go. A few talk to a real backend and skip unless
an environment variable names it, such as `RUNSCALER_TEST_DOCKER_SOCKET` for
the Docker workspace test.

### Tart tests

The Tart provider is tested at three levels:

- **In-process.** Commands are answered by a mock inside the test. These
  cover the provider's logic and run everywhere.
- **Real processes.** `internal/provider/tart_process_test.go` puts a
  stand-in `tart` shell script on `PATH`, so the provider starts, kills and
  waits for real processes. These run in CI on Linux and macOS, and they
  catch mistakes in how long a `tart run` process lives.
- **Real VMs.** The `TestTartIntegration_` tests in `internal/provider` and
  `internal/controller` boot VMs with the real `tart`. They skip unless
  `RUNSCALER_TEST_TART_IMAGE` is set.

No CI runs the third level. Tart needs Apple silicon, and GitHub-hosted
Apple silicon runners cannot run a VM inside themselves. Run it by hand before
a release that changes how runscaler calls `tart`, and after a Tart upgrade.

It needs an Apple silicon Mac with Tart, both of the host's macOS VM slots
free, and no runscaler using the same Tart home. Prepare a base image once:

```bash
scripts/prepare-tart-test-image.sh ghcr.io/cirruslabs/macos-sequoia-base:latest
```

The script clones the image to a local VM named `runscaler-test-base`,
installs a stand-in for the Actions runner in it, shuts it down and prints
the variables to export. The stand-in prints the runner's ready line and
keeps a `Runner.Listener` process alive, so the tests register nothing with
GitHub. Then:

```bash
export RUNSCALER_TEST_TART_IMAGE=runscaler-test-base
go test -p 1 ./internal/provider ./internal/controller -run TestTartIntegration_ -count=1 -v -timeout 20m
```

`-p 1` runs the two packages one after the other. Each boots its own VMs, and
a macOS host runs two at a time, so side by side they would compete for them.

| Variable | Meaning |
| --- | --- |
| `RUNSCALER_TEST_TART_IMAGE` | The prepared local VM. Unset skips the tests. |
| `RUNSCALER_TEST_TART_HOME` | The Tart home that holds it. Default: `~/.tart`. The tests do not read `TART_HOME`. |
| `RUNSCALER_TEST_TART_RUNNER_DIR` | Where the stand-in runner is inside the guest. Default: the path the script uses in an image whose account is `admin`. |

The tests name their VMs like runner VMs and delete them when they end. If a
run is killed, `tart list` shows what is left, and the next start of runscaler
on that Tart home removes it.
