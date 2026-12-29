# Runscaler

[![Release](https://img.shields.io/github/v/release/ysya/runscaler)](https://github.com/ysya/runscaler/releases)
[![Go Version](https://img.shields.io/github/go-mod/go-version/ysya/runscaler)](https://go.dev)
[![License](https://img.shields.io/badge/license-SUL%201.0-blue)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/ysya/runscaler)](https://goreportcard.com/report/github.com/ysya/runscaler)

[Website](https://runscaler.ysya.dev/) · [Config builder](https://runscaler.ysya.dev/configure/) | [English](README.md) | [繁體中文](README.zh-TW.md)

Runscaler auto-scales GitHub Actions self-hosted runners as Docker containers or macOS and Linux VMs. Powered by [actions/scaleset](https://github.com/actions/scaleset). The command-line executable is named `runner`.

Runners are **ephemeral** — each container/VM handles exactly one job and is removed upon completion. No Kubernetes required.

**Pre-1.0 stability:** Runscaler is under active development. Minor releases may
change or remove commands, configuration options, runner images, and cache
formats. Patch releases aim to preserve compatibility. Read the
[release notes](https://github.com/ysya/runscaler/releases) and
[upgrade requirements](#upgrade-requirements) before upgrading, and back up
configuration and data you need to keep.

## When to choose Runscaler

- You own a Docker host and want disposable runners that scale with GitHub Actions jobs, without operating Kubernetes.
- To test Windows jobs on an x64 Windows host, try the [Hyper-V container preview](images/actions-runner-windows/README.md).
- You own an Apple Silicon Mac and want fresh macOS or arm64 Linux VMs through Tart.
- You want one Go binary to manage scale sets on each host, with TOML configuration and CLI diagnostics.

You manage the hosts, runner images, credentials, and capacity. Ephemeral runners
do not remove the risks of Docker socket access or explicitly shared storage.
Read the [selection guide](https://runscaler.ysya.dev/guide/) for prerequisites,
an ARC and manually managed runner comparison, and limitations before choosing.

## Table of Contents

- [When to choose Runscaler](#when-to-choose-runscaler)
- [How It Works](#how-it-works)
- [Features](#features)
- [Quick Start](#quick-start)
  - [Linux system service](#linux-system-service)
  - [macOS user service](#macos-user-service)
- [Commands](#commands)
- [Documentation](#documentation)
- [Upgrade requirements](#upgrade-requirements)
- [License](#license)

## How It Works

```mermaid
flowchart LR
    A["GitHub Actions<br/>(job queue)"] -- long poll --> B
    subgraph H["Host: one runner process"]
        B["Scale-set manager"]
        E["Native cache-v2 receiver<br/>(Docker opt-in)"]
    end
    B -- Docker API --> C["Runner Containers<br/>(ephemeral)"]
    B -- Tart CLI --> D["macOS and Linux VMs<br/>(ephemeral)"]
    C -- private cache-v2 HTTP --> E
    E --> F["Private cache data directory"]
```

1. Registers a [runner scale set](https://docs.github.com/en/actions/hosting-your-own-runners/managing-self-hosted-runners-with-actions-runner-controller/about-actions-runner-controller) with GitHub
2. Long-polls for job assignments via the scaleset API
3. Spins up Docker containers or macOS and Linux VMs with JIT (just-in-time) runner configs
4. Removes containers/VMs automatically when jobs complete
5. Drains in-flight jobs on a graceful stop and reconciles resources left by an abnormal stop at the next startup

For opted-in Docker scale sets, the same `runner` process also starts the Go
cache-v2 receiver on a separate private HTTP listener. Cache-capable runner and
BuildKit containers reach it through `[actions-cache].advertise-url`; completed
entries and payloads live in `[actions-cache].data-dir`. No separate cache
daemon or container is required for the native mode. The receiver forwards
non-cache Results requests, including artifacts, to GitHub. An independently
managed receiver remains available through `docker.actions-cache-url`.
See [Host-local Actions cache](docs/local-actions-cache.md) for both modes.

## Features

- **Zero Kubernetes** — runs directly on any Docker host or Apple Silicon Mac
- **Ephemeral runners** — each job gets a fresh container/VM; explicit shared storage and Docker access still affect isolation
- **Auto-scaling** — scales from 0 to N based on job demand via long-poll (no cron, no polling delay)
- **Per-job Docker-in-Docker** — optional private disposable daemons, with host socket sharing retained as the default
- **macOS and Linux VMs via Tart** — native Apple Virtualization.framework with APFS Copy-on-Write cloning
- **Tart networking** — shared NAT by default, with optional host-interface bridging
- **Native Actions cache (Docker opt-in)** — built-in cache-v2 receiver with host-local retention and status visibility
- **Shared work volume** — optional named Docker volume for explicit cross-job file handoff
- **Multi-org support** — manage multiple scale sets from a single process, mixing Docker and Tart providers
- **Self-healing capacity** — replace containers/VMs that exit before GitHub reports job completion
- **Safe restarts** — SIGTERM/SIGQUIT stop new work and wait for in-flight jobs; startup reclaims containers/VMs left by hard kills
- **Operational safety** — one process per host, localhost-only health checks, and built-in rotating logs
- **Single binary** — no runtime dependencies beyond Docker (or Tart)
- **Config file or flags** — TOML config with CLI flag overrides

## Quick Start

Use the [config builder](https://runscaler.ysya.dev/configure/) to choose
your host and copy a TOML config. Save it at the path below and add your GitHub
[App or PAT](docs/configuration.md#github-credentials-and-pat-permissions) on
the host; the website never asks for credential contents. The Linux system
installer checks the config, Docker access, and GitHub credentials before starting.

### Linux system service

Docker scale sets require Docker API 1.49 or newer (Docker Engine 28.1+).

Start Docker on the host, then run:

```bash
curl -fsSL https://raw.githubusercontent.com/ysya/runscaler/main/install.sh | sudo sh
sudo install -d -m 0700 /etc/runner
sudoedit /etc/runner/config.toml  # Paste the TOML and fill the credential locally
sudo chmod 0600 /etc/runner/config.toml
sudo /usr/local/bin/runner service install --config-path /etc/runner/config.toml
sudo /usr/local/bin/runner status
```

The service uses a dedicated non-root account. In the builder, choose Docker
and enter the scale-set name you will use in `runs-on`. See
[Deployment](docs/deployment.md#service-layout) for user services, credential
environment files, and other installation methods.
After a successful install, runner prints a copyable `runs-on` line for each
configured scale set.

### macOS user service

Install [Tart](https://tart.run/) and pull a macOS or Linux image compatible with your
host; [Tart setup and image choices](docs/deployment.md#tart-prerequisites-macos)
has the commands. Then run from a local GUI login session:

```bash
curl -fsSL https://raw.githubusercontent.com/ysya/runscaler/main/install.sh | sh -s -- --user
mkdir -p ~/.config/runner
chmod 0700 ~/.config/runner
nano ~/.config/runner/config.toml  # Paste the TOML and fill the credential locally
chmod 0600 ~/.config/runner/config.toml
~/.local/bin/runner validate
~/.local/bin/runner service install --scope user
~/.local/bin/runner status
```

In the builder, choose Tart, enter the image you pulled, and use the scale-set
name you will put in `runs-on`. The LaunchAgent starts when you log in. A
Linux user service uses the same runner commands after a user installation;
see [Deployment](docs/deployment.md#service-layout).

In your workflow, use the name entered in the builder (also printed after
service installation):

```yaml
jobs:
  build:
    runs-on: my-runners
    steps:
      - uses: actions/checkout@v4
      - run: echo "Running on auto-scaled runner!"
```

For a foreground run or CLI flags, see [Commands](docs/commands.md) and
[Configuration](docs/configuration.md).

## Commands

| Command                  | Description                                            |
| ------------------------ | ------------------------------------------------------ |
| `runner run`             | Start the runner manager                               |
| `runner validate`        | Validate configuration and connectivity                |
| `runner status`          | Show capacity, jobs, native cache, and disk headroom |
| `runner doctor`          | Diagnose GitHub connectivity and orphaned containers/VMs |
| `runner cache`           | Show disk usage and retention policy for every cache store |
| `runner logs`            | Show/follow runner's rotating log file                  |
| `runner service`         | Install, regenerate (`--force`), start, stop, and inspect the service |
| `runner version`         | Show version, commit, build date, and runtime info     |
| `runner update`          | Update runner to the latest release                    |
| `runner update --check`  | Check for updates without installing                   |
| `runner update --restart` | Update, validate the config and restart the service   |
| `runner scaleset delete` | Remove a retired scale set from GitHub                 |

Details for each command are in [docs/commands.md](docs/commands.md).

## Documentation

| Guide | Covers |
| --- | --- |
| [Commands](docs/commands.md) | Status dashboard, updating, troubleshooting with `doctor`, logs, runner startup and failure recovery |
| [Configuration](docs/configuration.md) | Config file (TOML), GitHub App authentication, token security, CLI flags |
| [Host-local Actions cache](docs/local-actions-cache.md) | Built-in receiver architecture, external receiver option, rollout and recovery |
| [Caching](docs/caching.md) | What can be reclaimed, the disk guard, store retention settings, visibility |
| [Security & Isolation](docs/security.md) | Docker socket sharing, per-scale-set isolation settings, Tart VM isolation |
| [Deployment](docs/deployment.md) | Graceful shutdown, service layout, systemd |
| [Development](docs/development.md) | Building from source, architecture |

## Upgrade requirements

**The Tart warm pool is removed after v0.25.0.** Remove `[tart] pool-size`, its
per-scale-set form and the `--tart-pool-size` flag before restarting the
service. A config that still sets `pool-size`, even to `0`, does not load. To
have a runner ready before its job arrives, set `min-runners` to a fixed count,
or to `"auto"` for one spare while there is demand. Every Tart runner now starts
from a fresh clone, and a Linux scale set runs at most `max-runners` VMs. See the
[configuration guide](docs/configuration.md). The last release that accepts
`pool-size` is [v0.25.0](https://github.com/ysya/runscaler/releases/tag/v0.25.0).

**Breaking cache changes after v0.24.0.** Update affected configurations before
restarting the service.

- Remove `docker.cache-volumes`, `[[docker.cache]]` and their per-scale-set forms
  from the TOML, including empty `cache-volumes = []` and `cache = []` overrides.
  These keys now fail validation. Move tool caches into workflow cache steps and
  verify a cold save and a warm restore on separate runners. Keep the old Docker
  volumes for rollback. See [migration to Actions cache](docs/caching.md#migration-to-actions-cache).
- For the built-in receiver, keep `[actions-cache].advertise-url`, set
  `native-actions-cache = true` for the Docker scale set, and remove the matching
  `actions-cache-url`. The duplicate URL fails validation even with the switch
  enabled. For an external receiver, use its distinct `actions-cache-url` with
  native caching disabled for that set. `shared-volume` still supports file
  handoff between jobs.

Back up the previous binary and config. Validate the edited file with
`/path/to/new/runner validate --config /absolute/path/config.toml` before
draining and restarting the service. To roll back, drain the affected jobs and
restore the previous binary, config and workflow revision together. The last
release that accepts the retired keys is [v0.24.0](https://github.com/ysya/runscaler/releases/tag/v0.24.0).

`runner init` is removed. Create new config files with the
[config builder](https://runscaler.ysya.dev/configure/) and add credentials on the host.

The historical rename transition is retired. Releases contain only `runner-*`
archives. The `migrate` command, implicit root `runner --config` startup,
`--backend`, automatic `runscaler` config-directory search, old service names
and `RUNSCALER_TOKEN` fallback are no longer supported. Start the manager with
`runner run --config /absolute/path/config.toml`.

Use the current setting names before upgrading:

| Removed setting | Current setting |
| --- | --- |
| `backend` | `provider` |
| `docker.shared-volume-ttl` | `docker.shared-volume-max-age` |
| `tart.cache-space-budget` | `tart.cache-budget` |
| `tart.pool-size`, `--tart-pool-size` | `min-runners` |
| `RUNSCALER_TOKEN` fallback | `RUNNER_TOKEN` |

Removed TOML keys cause an explicit error; they are never silently translated
or ignored. Rename-era installations need manual preparation of their binary,
config and service definition before upgrading to this version. Existing data
and old backup files are left untouched. Current `runner` system services that
run as root remain supported and keep that identity through update/--force.

For standalone commands, config discovery checks the working directory, the
current user's runner config directory, then `/etc/runner`. Explicit `--config`
selects its exact path. Absolute `XDG_CONFIG_HOME` and `XDG_STATE_HOME` customize
user config/state; relative values are ignored. User service installation
records those values and its absolute config path, while management commands
select the installed service's config. The builder describes the standard
config paths; `service install --config-path` takes precedence over
`--config`.

## License

Runscaler uses the [Sustainable Use License 1.0 (SUL)](LICENSE). Personal use,
non-commercial use, and internal business use are free, including CI/CD for
your own products. Keep the original copyright and license notices.

The SUL allows redistribution free of charge for non-commercial purposes.
Selling Runscaler or offering it as a paid managed service requires a separate
license. See the [licensing FAQ](https://runscaler.ysya.dev/guide/#license) for
internal CI/CD, paid managed services, and provider integrations.

Previously published MIT versions, including v0.23.0, remain under the
[MIT License](https://github.com/ysya/runscaler/blob/v0.23.0/LICENSE).
The historical appendix in `LICENSE` includes the original MIT text and
copyright notice.
