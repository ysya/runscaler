# Configuration

[English](configuration.md) | [繁體中文](configuration.zh-TW.md)

Configuration can be provided via a TOML config file (`--config`) or CLI flags. When both are provided, CLI flags take priority over config file values.

Unknown config keys (typos, options from another version) are not silently
ignored: `runner run` logs a warning for each and keeps starting, while
`runner validate` fails on them. The same applies to single-mode keys
(`url`, `name`, `token`, `github-app`, `labels`, `min-runners`) left at the top level
when `[[scaleset]]` entries exist.

<a id="github-credentials-and-pat-permissions"></a>

## GitHub credentials and PAT permissions

Use a [GitHub App](#github-app-authentication) or Personal Access Token
(PAT) for the target organization or repository. PAT permissions depend on
the token type and runner level:

| Token type | Organization runners | Repository runners |
| --- | --- | --- |
| Classic PAT | `admin:org` | `repo` |
| Fine-grained PAT | Self-hosted runners: **Read and write** + Administration: **Read** | Administration: **Read and write** |

The token owner must be an organization owner for organization runners, or
have admin access to the repository for repository runners. Fine-grained PATs
targeting an organization may also require
[administrator approval](https://docs.github.com/en/organizations/managing-programmatic-access-to-your-organization/setting-a-personal-access-token-policy-for-your-organization),
depending on organization policy.

## Config File (TOML)

For the [Windows x64 preview](../images/actions-runner-windows/README.md), use the bundled configuration. It requires Hyper-V isolation, a local Windows image and no Docker daemon access for jobs. The Docker socket, cleanup and logging defaults below describe Linux and macOS.

**Docker provider (default):**

```toml
# config.toml
url = "https://github.com/your-org"
name = "my-runners"
token = "ghp_xxx"
max-runners = 10
min-runners = 0
labels = ["self-hosted", "linux"]
runner-image = "ghcr.io/actions/actions-runner:latest"
runner-group = "default"
log-level = "info"
log-format = "text"
concurrent = 10                          # host-wide across all scale sets; 0 = automatic sum
# log-file = "/var/log/runner/runner.log" # default: /var/log/runner/runner.log (root), ~/.local/state/runner/runner.log (Linux), ~/Library/Logs/runner/runner.log (macOS); "" disables
health-address = "127.0.0.1"              # localhost-only by default
health-port = 8080
# drain-timeout = "2h"                    # 0s disables graceful drain

[docker]
socket = "/var/run/docker.sock"
dind = true
# workspace-root = "/home/runscaler/runner-workspaces" # Linux: private host directory for runner Docker socket proxies
shared-volume = "/shared"
# shared-volume-max-age = "168h"        # delete shared-volume files older than this; unset = never reclaimed
# buildx-cleanup = true                 # opt in only on a runner-dedicated daemon
# buildx-cleanup-ttl = "24h"            # remove buildx builders older than this
# buildx-cleanup-interval = "6h"        # how often the buildx sweep runs
# prune = true                          # opt in only on a runner-dedicated daemon
# prune-interval = "6h"                 # how often the runtime prune sweep runs
# prune-ttl = "24h"                     # remove stopped containers and dangling images older than this
# build-cache-max-age = "168h"          # prune build cache entries not used within this window
# build-cache-budget = 0                # cap daemon build cache to N GB (0 = no cap)
```

## Docker daemon modes

`daemon-mode` accepts `host`, `dind`, or `none`:

| Mode | Docker access inside the runner |
| --- | --- |
| `host` | Share the outer daemon's socket and Docker resources across jobs |
| `dind` | Give each runner its own disposable Docker daemon and storage |
| `none` | Do not provide a Docker daemon socket |

An omitted or explicitly empty `daemon-mode` uses the legacy `dind` boolean:
`true` (the default) means `host`; `false` means `none`. An explicit nonempty
mode wins over that boolean, including an inherited `dind = false`. Scale-set
entries inherit the new options in the same way as other Docker settings;
`daemon-mode = ""` in an entry restores the legacy boolean fallback.

To opt in to real per-job DinD, set these options in your existing Docker table:

```toml
[docker]
daemon-mode = "dind"
# dind-image = "docker:29-dind"
# dind-startup-timeout = "120s" # must be positive
# dind-memory = 0              # MB, 0 = unlimited
# dind-cpu = 0                 # cores, 0 = unlimited
# dind-pids-limit = 0          # 0 = unlimited
# platform = "linux/amd64"     # applies to both runner and daemon images
```

**Private registry images.** Run `docker login <registry>` as the account running
Runscaler. At startup and whenever a local runner or DinD image is missing,
Runscaler looks up credentials for that image's registry in
`$DOCKER_CONFIG/config.json` or, by default, `$HOME/.docker/config.json`.
A registry with no saved credentials is pulled anonymously. For a system service,
configure the service account's Docker login. If using a credential helper, make
the helper available on the service's `PATH` and its credential store accessible
to that account.

`docker.socket` always selects the outer daemon used for provisioning. In DinD
mode its socket is never mounted into either job container. The default daemon
image is `docker:29-dind`; the runner and daemon images are prepared on each
configured outer daemon. DinD supports Linux images and the standard
`/home/runner` runner layout. Choose a `platform` supported by both images.
The daemon limits apply separately from runner `memory`, `cpu`, and `pids-limit`;
allow capacity for both containers and the daemon's nested workloads.

Every runner, including an idle `min-runners` instance, owns a fresh daemon.
Startup waits for `docker info` readiness within `dind-startup-timeout` before
starting the runner. A daemon failure stops its runner. Completion or
cancellation removes the daemon, its nested containers, images, networks,
daemon-created named volumes, and build cache together with the instance's temporary storage. No
daemon is reused for a later job. Interrupted startup or removal leaves labeled
resources discoverable by startup reconciliation and `runner doctor --fix`.

The runner uses a private Unix socket and shares the daemon's network namespace,
so published inner service ports are reachable through runner localhost. The
workspace and runner externals are mounted at the same paths in both containers.
An explicit `shared-volume` persists across jobs and is mounted at the same path
in both containers. Other nested bind-mount source paths refer to the daemon
container's filesystem. In DinD mode the shared path must not equal, contain,
or sit below `/var/run`, `/run`, `/var/lib/docker`,
`/home/runner/_work`, or `/home/runner/externals`.

`workspace-root` is only for host-socket mode and cannot be combined with `dind` or `none`. DinD already shares a private per-job workspace without a host socket proxy. Its `network` may select a named network, but cannot use `host` or `container:<id>`.

On a Linux host using the Docker socket, a container action's workspace bind
otherwise resolves on the host instead of inside its runner container. To
support those actions, create `workspace-root` as a `0700` directory owned by
the manager user, then set it in the applicable `[docker]` or
`[scaleset.docker]` table. Each runner gets its own local Docker volume mounted
at `/home/runner/_work` and a Unix socket proxy under `workspace-root`. The
proxy translates container bind sources beneath `/home/runner/_work` to that
volume's daemon-side mountpoint. The path inside the runner stays stable for
cache clients. Runner cleanup removes workspace-bound child containers and the
volume after the job completes or is cancelled. After a manager crash, startup
reclaims unused workspace volumes and socket directories while retaining any
volume still mounted by a Docker container. This option requires `dind = true`.
The proxy only translates those bind paths: it passes every other Docker API
request to the host daemon unchanged, so jobs keep the root-equivalent access
described in [Security & Isolation](security.md).

When runners build images with `docker buildx` (e.g. via
`docker/setup-buildx-action`), each run can leave behind a BuildKit builder
container plus a multi-GB `buildx_buildkit_*_state` volume. On a persistent host
sharing one Docker daemon these accumulate until the disk fills. On a daemon
dedicated to runners, opt in with `buildx-cleanup = true`; runner then removes
builders older than `buildx-cleanup-ttl`. Do not enable it when persistent
builders or unrelated workloads share the daemon.

Beyond buildx builders, jobs mounting the host Docker socket leave dangling
images, stopped containers, and daemon build cache behind on every build. The
runtime prune sweep (opt in with `prune = true`) reclaims these on a timer while
runner is up: stopped containers and dangling images older than `prune-ttl`,
build cache not used within `build-cache-max-age`, and — with
`build-cache-budget` set — build cache above the GB cap. It assumes the daemon
is dedicated to runners: matching objects are treated as job garbage
regardless of what created them. Keep it disabled on a shared daemon.

`prune`/`buildx-cleanup` being off only turns off *this* daemon's routine
sweep — the host-wide disk guard (see [Caching](caching.md)) still reclaims
through both once a filesystem is actually under pressure, regardless of
these switches.

**Tart provider (macOS and Linux guests):**

```toml
# config.toml
provider = "tart"
url = "https://github.com/your-org"
name = "macos-runners"
token = "ghp_xxx"
max-runners = 2          # macOS guests are capped at 2 per host; larger values are capped
runner-image = "ghcr.io/cirruslabs/macos-golden-gate-xcode:latest"
labels = ["self-hosted", "macOS"]
log-level = "info"

[tart]
cpu = 4                  # CPU cores per VM (0 = use image default)
memory = 8192            # Memory in MB per VM (0 = use image default)
runner-dir = "/Users/admin/actions-runner"  # default
# home = "/Volumes/Data/tart"          # TART_HOME for the tart CLI ("" = ~/.tart)
# cache-budget = 80                    # cap OCI/IPSW cache to N GB via `tart prune` (0 = disabled)
# cache-cleanup-interval = "24h"       # how often the prune sweep runs
# mtu = 0                              # guest MTU: 0 = match a VPN tunnel (default), -1 = off, 1280–1500 = fixed
# dns = ["1.1.1.1", "8.8.8.8"]         # guest resolvers ([] = keep the one Tart's NAT hands out)
# net-bridged = "en0"                  # bridge VMs to this host interface instead of Tart's NAT
# net-softnet = false                  # boot VMs with Tart's Softnet isolation (softnet setuid root on PATH)
# net-softnet-block = ""               # Softnet block rules, e.g. "out @host" (Softnet admits the host gateway by default)
# net-softnet-allow = ""               # Softnet allow rules, e.g. "out proto udp @host port 53,out proto tcp @host port 53"
# clone-min-free-gb = 0                # refuse to clone a VM below this many GiB free on TART_HOME (0 = off)
```

runscaler detects each Tart image's guest OS at startup; no guest setting is
needed. macOS guests share Apple's two-VM host limit: larger `max-runners`
values are capped at 2. A `min-runners` above 2, alone or summed across macOS
scale sets, stops startup. Linux guests do not consume macOS permits. Each
Linux scale set can run up to `max-runners` VMs; omitted `max-runners` defaults
to 10. Set these values for the host's available CPU and memory.

A VM takes about half a minute to boot. To have a runner ready before its job
arrives, set `min-runners`: a fixed count, or `auto` for one spare while there
is demand. The `[tart] pool-size` setting and its `--tart-pool-size` flag have
been removed, and a config that still sets `pool-size` does not load.

<a id="linux-guests"></a>

**Linux guests.**

Linux images need the Tart Guest Agent running, an arm64 GitHub Actions
runner installed with executable `run.sh` at `runner-dir`, and `pgrep` for
readiness checks. Network tuning also needs passwordless `sudo` for the guest
agent's `admin` user and `ip`; DNS overrides need `resolvectl`. If it is absent,
DNS stays as provided by the image. Prepare a golden VM with these tools
before using it as a runner image. Tart's base Linux images start with a 20 GB
disk; bake a larger golden image when jobs need more space.

For example, clone `ghcr.io/cirruslabs/ubuntu:latest` to a local VM named
`ubuntu-runner`, install the runner and required tools, then stop the VM and use:

```toml
provider = "tart"
url = "https://github.com/your-org"
name = "linux-tart-runners"
token = "ghp_xxx"
runner-image = "ubuntu-runner" # prepared from ghcr.io/cirruslabs/ubuntu:latest
max-runners = 4
labels = ["self-hosted", "linux", "arm64"]

[tart]
cpu = 4
memory = 8192
```

See the guest detection and capacity rules above. A Linux Tart scale set uses
the same `[[scaleset]]` structure as the macOS set in the mixed-provider example.

With `home` set, point your own tart commands at the same directory —
`TART_HOME=/Volumes/Data/tart tart list`. A bare `tart list` reads `~/.tart`
and shows none of runner's images or VMs.

Xcode VM images are huge (50–80 GB each) and `:latest` tags accumulate old
layers under `$TART_HOME/cache/` — set `cache-budget` to keep it bounded.
The sweeper only touches OCI/IPSW caches, never your local VMs. Before every
prune it marks each Tart scale set's `runner-image` as just used, so a week
without jobs no longer evicts the image the next job clones from, and under
`cache-budget` that image is evicted last.

**Hosts behind a VPN (Cloudflare WARP, Tailscale exit nodes, corporate
VPNs).** A tunnel that cannot carry 1500-byte packets breaks the VMs while the
host itself keeps working: the guest advertises a full-size TCP MSS, servers
answer with 1500-byte packets the tunnel drops, and every TLS handshake from
the VM stalls — the runner starts but never connects, so jobs stay queued. By
default (`mtu = 0`) runner looks up the host's route to the scale set's GitHub
host before each runner starts and, when that route's MTU is below 1500, sets
the guest's MTU to match (`sudo -n ifconfig` on macOS or `sudo -n ip link`
on Linux). Set a fixed `mtu` if the tunnel only carries some destinations, or
`-1` to leave guests alone. Tart's NAT also proxies DNS through the host, and
that proxy can stop answering after the host's VPN disconnects; set `dns` to
give the guests resolvers of their own.

**Choosing Tart networking (v0.12.0+).** Shared NAT remains the default. If
your VMs already obtain an address and connect to GitHub, keep `net-bridged`
unset or empty; upgrading does not require a networking change. NAT keeps
the VMs on the host's private network rather than giving each VM an address
on your LAN.

**Hosts whose NAT does not serve guests.** Tart's shared NAT depends on the
host's `bootpd` to hand each guest a lease. When it does not, the guest comes
up on a link-local `169.254.x.x` address with no route out, the runner never
reaches GitHub, and jobs stay queued. Set `net-bridged` to a host interface
(`net-bridged = "en0"`, the BSD device name `ifconfig` shows for the active
Ethernet or Wi-Fi) and every VM boots with `tart run --net-bridged=<interface>`, taking
its address from the LAN's DHCP server instead. Bridging connects each VM
directly to that LAN; it does not create a private runner network. The image
must leave the guest's network service on DHCP. The CLI equivalent is
`runner run --config config.toml --tart-net-bridged en0`. In multi-scale-set
configs, `[tart] net-bridged` is inherited; set `[scaleset.tart] net-bridged = ""`
to return an individual scale set to NAT.

Bridged guests do not leave through the host's
routing table, so `mtu = 0` no longer matches a host tunnel for them; a fixed
`mtu` and `dns` still apply. Bridged VM MAC addresses are derived from the host
interface's hardware address and the shared host slot, rather than reusing
the same fixed slot addresses on every host. The address stays stable for
the same interface hardware address and slot, allowing DHCP lease reuse;
changing the host interface's hardware address changes the VM addresses.
Startup fails and the clone is cleaned up if its bridged MAC cannot be read or
written safely. The DHCP server still controls IP allocation: this MAC policy
does not guarantee a fixed IP or resolve duplicated DHCP client identifiers
inside cloned images. Before relying on a bridged deployment, verify that
two concurrent VMs obtain distinct addresses and complete jobs after repeated
VM creation and removal; include multiple Mac hosts if they share the LAN.

**Docker networking.** These Tart settings do not apply to Docker runners.
They use Docker's default bridge unless `[docker] network` selects another
existing network. Docker manages address allocation; a dedicated Docker
bridge can already be selected with that setting (see
[Security & Isolation](security.md)).

**Runner start-up check.** A runner that dies or never reaches GitHub leaves
its VM running, so runner hands a VM over only once the runner inside prints
`Listening for Jobs` and is still alive a few seconds later — the moment
GitHub refuses a retired runner version. If it exits first, or has not
connected within 5 minutes, runner deletes the VM, logs `Failed to start
runner` with the runner's own output (or the tail of its `_diag` log), and
retries.

**Custom VM images.** `runner-image` accepts a local VM name as well as an
OCI reference: startup checks `tart list` first and only pulls when the name
is absent. To bake project dependencies into the image (simulator runtimes,
CocoaPods/SPM caches, extra toolchains), clone a Cirrus Labs image, provision
it, stop it, and point `runner-image` at the result:

```bash
tart clone ghcr.io/cirruslabs/macos-golden-gate-xcode:latest ios-golden
tart run ios-golden --no-graphics &
tart exec -it ios-golden zsh      # runs as admin; install tools, warm caches
tart stop ios-golden
```

```toml
runner-image = "ios-golden"       # local VM — no registry needed
```

Every job still boots a fresh copy-on-write clone; runner never starts the
golden VM itself. Share it across hosts with `tart login ghcr.io` followed by
`tart push ios-golden ghcr.io/<org>/ios-golden:latest`, or make the build
reproducible with the
[Packer tart builder](https://github.com/openai/tart/blob/main/docs/integrations/packer.md)
and [macos-image-templates](https://github.com/cirruslabs/macos-image-templates).
Whatever the base, the image must keep the
[Tart Guest Agent](https://github.com/openai/tart/blob/main/docs/blog/posts/2025-06-01-tart-guest-agent.md)
running — runner drives VMs through `tart exec`, not SSH, and every
non-vanilla Cirrus Labs image already ships it — and must have the GitHub
Actions runner unpacked at `runner-dir` with an executable `run.sh`.
Provisioning the golden VM occupies one of the host's two macOS VM slots, so
do it while runner is not at capacity.

**Runner version retirement.** GitHub retires runner versions server-side:
each release gets a `runtime_deprecates_at` date some weeks after newer
releases ship, and a runner still on a retired version is refused on its first
poll for messages with
`Runner version vX.Y.Z is deprecated and cannot receive messages`, and exits.
The scale set still shows Online while every runner it starts dies, so jobs
stay queued; on Tart the start-up check above logs the refusal. Every
ephemeral container or VM starts at the runner version baked into its image,
and `disable-update` cannot change that: the update instruction arrives on the
same message poll GitHub refuses (see
[community discussion #206494](https://github.com/orgs/community/discussions/206494)),
so `disable-update = false` only makes a still-supported runner download the
latest release before its first job — it does not rescue a retired one. That
is why runner defaults to `disable-update = true` and the runner is refreshed
with the image instead: rebuild the container image, or replace
`actions-runner` in your golden VM. To see how long a version has left:

```bash
gh api repos/<owner>/<repo>/actions/runners/deprecations/<version>   # runtime_deprecates_at
```

The org-level endpoint (`orgs/<org>/actions/runners/deprecations/<version>`)
needs the `admin:org` scope.

## Runner environment variables

`env` adds `NAME=value` variables to runner containers, for example proxy
settings or an endpoint that a custom runner image reads:

```toml
[docker]
env = ["HTTPS_PROXY=http://proxy.internal:3128", "NO_PROXY=localhost"]
```

A list in `[scaleset.docker]` replaces the one in `[docker]`. Runner rejects
the variables it sets itself: `ACTIONS_RUNNER_INPUT_JITCONFIG`, `DOCKER_HOST`
and `SHARED_DIR`, and `CUSTOM_ACTIONS_RESULTS_URL` while a local Actions cache
is configured. Every job, and anyone with access to the Docker daemon, can read
these values, so do not put secrets in them.

These variables reach only the runner container. With `daemon-mode = "dind"`,
proxy settings here do not configure the private Docker daemon, so they do not
apply to its image pulls.

## Leaked runner registration sweep (opt-in)

When a provider fails after a successful JIT response, runscaler retains the
returned runner ID and directly deregisters it. Failed deregistration is retried
independently of runner demand. GitHub's refusal because a runner holds a job is
respected. This applies to both Docker and Tart, without enabling a sweep.

A crash or lost JIT response can leave an unknown registration. The optional
recovery sweep discovers these by listing an organization runner group:

```toml
registration-sweep-mode = "log"        # off (default), log or remove
# registration-sweep-interval = "10m"  # default 10m, at least 1m
```

A sweep runs once at startup (after the orphan reconcile), then every
`registration-sweep-interval`, and once after a failed start (at most once a minute). It
never runs per reconcile pass. A runner is removed only when all of these
hold: GitHub reports it offline and not busy; its name has the exact form
runner gives its runners (`runner-` and 8 lowercase hex digits); this process
has no instance or pending registration cleanup of that name, read after the list returned;
and the scale set API reports that the runner belongs to this scale set.
The runner ID and name returned by that lookup must exactly match the REST
listing, and both IDs must be positive. Missing, invalid or mismatched identity
is retained, logged as a warning and counted in the sweep's `errors` summary.
One sweep removes at most 20 registrations and is bounded by a two-minute
timeout. A removal GitHub refuses (for example, a job still holds the runner)
is logged and left for the next sweep.

- `log` writes one line per leaked registration (runner ID and name) and
  removes nothing. Start with it, check the IDs, then switch to `remove`.
- Every sweep logs one summary line: listed, candidates, removed, gone,
  deferred and errors.
- Organization scale sets only: the list uses
  `GET /orgs/{org}/actions/runner-groups/{group_id}/runners`. A repository or
  enterprise registration URL with `registration-sweep-mode` other than `off` fails
  validation. The credentials above already grant the read it needs; a
  GitHub App token for the sweep asks only for organization
  **Self-hosted runners: Read**.
- The sweep assumes exactly one runner process serves each scale set. A
  second process serving the same scale set has instances this one cannot
  see, and the sweep would remove their registrations while they boot.

## Host-local Actions cache (opt-in)

For the built-in Go receiver, set `[scaleset.docker] native-actions-cache = true`.
The manager uses `[actions-cache].advertise-url` for that scale set. The default
is false. Set it to false on a scale set to override an inherited true value.
For native mode, omit `actions-cache-url`. If `[docker]` supplies an external URL,
set `actions-cache-url = ""` in `[scaleset.docker]` to clear it for this set. A URL
matching the enabled native receiver's advertised URL fails validation even
with `native-actions-cache = true`. To use an external receiver, set its
distinct `actions-cache-url` with native mode disabled for that set.
Use the unified `actions-runner` image and pin an immutable digest during canary validation.
A stock runner or the bare fork base image is insufficient: the final variant
must provide Runscaler's verified capability checker before accepting work.

The endpoint must be an absolute HTTP(S) URL with a host and literal trailing
slash. Credentials, queries and fragments are rejected without echoing their
values in validation errors. Runscaler does not repair or normalize an invalid URL.
The actual runner and sibling BuildKit must both reach the advertised endpoint.

```toml
[[scaleset]]
url = "https://github.com/<owner>"
name = "runscaler-local-cache-canary"
labels = ["runscaler-local-cache-canary"]
token = "env:RUNNER_TOKEN"
max-runners = 1
runner-image = "ghcr.io/ysya/actions-runner:latest"

[scaleset.docker]
platform = "linux/amd64"
native-actions-cache = true
```

Keep the receiver's data outside job mounts. For rollback, drain affected
scale sets before restoring the prior endpoint and config. Disabling native
caching and resuming unchanged cache actions can send payloads to GitHub.
See [service setup, supported clients and recovery](local-actions-cache.md).

When upgrading from v0.24.0 or earlier, remove `cache-volumes` and `cache`
from global and per-scale-set Docker settings, including empty overrides.
See [migration to Actions cache](caching.md#migration-to-actions-cache).

### Native Go receiver (opt-in)

The manager can host an opt-in cache-v2 receiver on a separate private listener.
Its isolated signed-job acceptance and a provider-managed Linux amd64 canary
have passed. Detailed run evidence is kept in private operator notes. Each new
host still needs its own image, endpoint, and workflow validation. Keep the
existing Rust service and data as a rollback endpoint, if present, until its
retention is decided. A new native deployment needs no Rust service. The global
table is not inherited by scale sets:

```toml
[actions-cache]
enabled = true
listen-address = "172.18.0.1:32500"
advertise-url = "http://cache.internal:32500/"
data-dir = "/var/lib/runner/native-actions-cache"
max-size-bytes = 53687091200
max-idle-days = 30
# audiences = ["an-exact-verified-runtime-audience"]
```

Use an actual private host IP for `listen-address` and a URL reachable from
both runner and sibling BuildKit containers. The directory must be new, private,
and separate from any existing external receiver volume. The receiver uses
GitHub's token issuer/JWKS and Results upstream by default. `token-issuer` and
`jwks-url` may be set together for a trusted HTTPS issuer;
`upstream-results-url` is a fixed HTTPS origin.
There is no token-validation bypass. `native-actions-cache = true` requires the
global receiver to be enabled; the scale set gets its advertised URL automatically.
Other scale sets retain their configured endpoint. The text and JSON forms of
`runner status` report native readiness, completed entries and bytes when enabled;
the text view also compares usage with the shared retention target. `runner cache`
provides more detailed storage information.

## GitHub App Authentication

GitHub App authentication is supported for organization and repository runners.
Install the App on the organization or repository that owns the runners. For
organization runners, grant organization **Self-hosted runners: Read and write**.
For repository runners, grant repository **Administration: Read and write**;
repository **Metadata: Read-only** is included. Enterprise-level runners require
a PAT. See GitHub's [runner authentication guide](https://docs.github.com/en/actions/how-tos/manage-runners/use-actions-runner-controller/authenticate-to-the-api)
for App registration and permission details.

Configure the App's Client ID (preferred; a numeric App ID as a string also works),
Installation ID, and exactly one private-key source. These IDs are different;
the Installation ID identifies this App's installation on the target owner.
See [GitHub's JWT guide](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-json-web-token-jwt-for-a-github-app).

```toml
url = "https://github.com/your-org"
name = "app-runners"
max-runners = 2

github-app.client-id = "Iv1.example"
github-app.installation-id = 123456
github-app.private-key-file = "/absolute/path/to/runner-app.pem"
# Alternatively, replace private-key-file with an environment variable name:
# github-app.private-key-env = "RUNNER_GITHUB_APP_KEY"
```

The key must be an unencrypted RSA PEM key (PKCS#1 or PKCS#8), at most 64 KiB.
Use an absolute file path and keep the file outside the repository with private
permissions, such as `0600`. For an environment source, the named variable must
contain the complete PEM value with real newlines; the config stores only its
name. Keys are read when a client is created, so restart the manager after
rotating a key. The SDK signs JWTs and exchanges credentials as needed.

Generated service definitions do not copy App key environment variables from
the installing shell. Use a key file for these services, or supply the variable
through the service manager explicitly.

When App configuration is present, the `RUNNER_TOKEN` fallback is ignored.
An explicit `token` or `--token` together
with App configuration is an error. Incomplete App settings also fail instead
of silently selecting PAT authentication.

App credentials, like PAT credentials, are never inherited by `[[scaleset]]`
entries. Configure each installation independently; App and PAT scale sets can
run in the same process:

```toml
[[scaleset]]
url = "https://github.com/org-a"
name = "app-runners"
github-app.client-id = "Iv1.example"
github-app.installation-id = 123456
github-app.private-key-env = "ORG_A_APP_KEY"

[[scaleset]]
url = "https://github.com/org-b"
name = "pat-runners"
token = "env:ORG_B_TOKEN"
```

The [config builder](https://runscaler.ysya.dev/configure/) can produce single or
multiple scale sets and App references without receiving the private key. Save the copied
TOML locally, then put the key file at the configured absolute path.

`run`, `validate`, `doctor`, and `scaleset delete` use the same auth selection.
`doctor` performs read-only API probes for every configured scale set;
`validate` also checks provider connectivity and configuration.

## Token Security

Avoid passing tokens as CLI flags (visible in `ps` output). Two alternatives:

**Option 1: `RUNNER_TOKEN` environment variable** — automatically used when no `--token` flag or config value is set:

```bash
export RUNNER_TOKEN=ghp_xxx
runner run --url https://github.com/org --name my-runners
```

**Option 2: `env:` syntax in config file** — reference any environment variable by name:

```toml
token = "env:GITHUB_TOKEN"  # reads from $GITHUB_TOKEN at startup
```

Priority: `--token` flag > config file value (including `env:` resolution) > `RUNNER_TOKEN` env var. `RUNNER_TOKEN` is only a fallback: it is ignored whenever a token is configured.

**Multiple scale sets (mixed Docker + Tart):**

```toml
# Global defaults (inherited by all scale sets)
runner-image = "ghcr.io/actions/actions-runner:latest"
runner-group = "default"
max-runners = 10
log-level = "info"

[docker]
socket = "/var/run/docker.sock"
dind = true

# Each [[scaleset]] runs independently.
# Inherits global settings if omitted.

[[scaleset]]
url = "https://github.com/your-org"
name = "linux-runners"
token = "ghp_aaa"

[[scaleset]]
provider = "tart"
url = "https://github.com/your-org"
name = "macos-runners"
token = "ghp_bbb"
max-runners = 2
runner-image = "ghcr.io/cirruslabs/macos-golden-gate-xcode:latest"
labels = ["self-hosted", "macOS"]
[scaleset.tart]
cpu = 4
```

## CLI Flags

| Flag                | TOML key             | Default                                 | Description                                       |
| ------------------- | -------------------- | --------------------------------------- | ------------------------------------------------- |
| `--config`          |                      |                                         | Path to TOML config file                          |
| `--url`             | `url`                | (required)                              | Registration URL (org or repo)                    |
| `--name`            | `name`               | (required)                              | Scale set name (used as `runs-on` label)          |
| `--token`           | `token`              | (required for PAT mode)                 | GitHub Personal Access Token                      |
| `--github-app-client-id` | `github-app.client-id` | (unset)                              | GitHub App Client ID or numeric App ID as a string |
| `--github-app-installation-id` | `github-app.installation-id` | (unset)                  | GitHub App installation ID                        |
| `--github-app-private-key-file` | `github-app.private-key-file` | (unset)                | Absolute path to an RSA PEM key                   |
| `--github-app-private-key-env` | `github-app.private-key-env` | (unset)                  | Name of the environment variable containing the PEM key |
| `--provider`        | `provider`           | `docker`                                | Instance provider (`docker` or `tart`)             |
| `--max-runners`     | `max-runners`        | `10`                                    | Maximum concurrent runners                        |
| `--concurrent`      | `concurrent`         | `0` (sum of `max-runners`)              | Host-wide maximum across all scale sets           |
| `--min-runners`     | `min-runners`        | `0`                                     | Fixed idle count or `auto` for one temporary spare |
| `--labels`          | `labels`             | `<name>`                                | Runner labels (comma-separated)                   |
| `--runner-group`    | `runner-group`       | `default`                               | Runner group name                                 |
| `--runner-image`    | `runner-image`       | `ghcr.io/actions/actions-runner:latest` | Runner image (Docker image or Tart VM image)      |
| `--docker-platform` | `[docker] platform` | unset | Container platform. Use `windows/amd64` for Windows |
| `--docker-isolation` | `[docker] isolation` | unset | The Windows preview requires `hyperv` |
| `--docker-socket`   | `[docker] socket`    | `/var/run/docker.sock`                  | Docker socket path (Docker provider)               |
| `--dind`            | `[docker] dind`      | `true`                                  | Mount Docker socket into runners (Docker provider) |
| `--docker-daemon-mode` | `[docker] daemon-mode` | `""` (legacy fallback) | `host`, `dind`, or `none`; nonempty mode overrides `--dind` |
| `--dind-image` | `[docker] dind-image` | `docker:29-dind` | Image for each private daemon |
| `--dind-startup-timeout` | `[docker] dind-startup-timeout` | `120s` | Positive per-job daemon startup timeout |
| `--dind-memory` | `[docker] dind-memory` | `0` (unlimited) | Memory in MB per daemon, separate from runner memory |
| `--dind-cpu` | `[docker] dind-cpu` | `0` (unlimited) | CPU cores per daemon, separate from runner CPU |
| `--dind-pids-limit` | `[docker] dind-pids-limit` | `0` (unlimited) | Processes and threads per daemon |
| —                   | `[docker] workspace-root` | unset                              | Private Linux host directory for per-runner Docker socket proxies |
| `--shared-volume`   | `[docker] shared-volume` |                                     | Shared Docker volume path (Docker provider)        |
| `--tart-cpu`        | `[tart] cpu`         | `0` (image default)                     | CPU cores per VM (Tart provider)                   |
| `--tart-memory`     | `[tart] memory`      | `0` (image default)                     | Memory in MB per VM (Tart provider)                |
| `--tart-runner-dir` | `[tart] runner-dir`  | `/Users/admin/actions-runner` (macOS), `/home/admin/actions-runner` (Linux) | Runner install directory inside Tart VM           |
| `--tart-net-bridged` | `[tart] net-bridged` | `""` (Tart's NAT)                      | Host interface to bridge each VM to               |
| `--tart-net-softnet` | `[tart] net-softnet` | `false` (Tart's NAT) | Boot each VM with `tart run --net-softnet` (cannot be combined with net-bridged) |
| `--tart-net-softnet-block` | `[tart] net-softnet-block` | `""` | Softnet rules passed verbatim to `tart run --net-softnet-block=` (requires net-softnet). Softnet admits guest traffic to the host gateway unless a rule such as `out @host` blocks it |
| `--tart-net-softnet-allow` | `[tart] net-softnet-allow` | `""` | Softnet rules passed verbatim to `tart run --net-softnet-allow=` (requires net-softnet), e.g. the host's DNS: `out proto udp @host port 53,out proto tcp @host port 53` |
| `--tart-clone-min-free-gb` | `[tart] clone-min-free-gb` | `0` (no floor) | Refuse every `tart clone` (runner VMs, the clone startup guest inspection falls back to, the cache prune's mark-used clone) while the filesystem of TART_HOME (`[tart].home`, else `$TART_HOME`, else `~/.tart`) has fewer GiB free; an unreadable free space also refuses, and a refused mark-used clone is logged while cache pruning continues |
| `--registration-sweep-mode`      | `registration-sweep-mode`         | `off`                                   | Leaked JIT registration sweep: `off`, `log` (report only) or `remove`; organization scale sets only (see [Leaked runner registration sweep](#leaked-runner-registration-sweep-opt-in)) |
| `--registration-sweep-interval`  | `registration-sweep-interval`     | `10m`                                   | Period between leaked-registration sweeps (at least `1m`) |
| `--log-level`       | `log-level`          | `info`                                  | Log level (debug/info/warn/error)                 |
| `--log-format`      | `log-format`         | `text`                                  | Log format (text/json)                            |
| `--dry-run`         | `dry-run`            | `false`                                 | Validate everything without starting listeners    |
| `--health-address`  | `health-address`      | `127.0.0.1`                             | Health check listen address                       |
| `--health-port`     | `health-port`        | `8080`                                  | Health check HTTP port (0 to disable)             |

Process-wide `drain-timeout` and advanced tuning keys (cleanup, Actions cache,
isolation) are config-file only by design — see `config.example.toml` for the
full list.

Like GitLab Runner, `concurrent` limits runners across the manager, while
`max-runners` is each scale set's local limit. The controller reserves global
capacity before JIT/provider startup. Every scale set's `min-runners` floor is
reserved before FIFO surplus capacity is handed out. With `concurrent = 0`,
the limit is the sum of effective `max-runners` values after macOS caps.

With `min-runners = "auto"` (or `--min-runners auto`), a scale set starts
cold. While GitHub reports assigned jobs, it targets one extra runner for
the next job. Once demand drops to zero, the target is one for five minutes,
then zero. A new job starts a new activity period. Each runner still handles
one job. The spare counts toward both capacity limits and can occupy a slot
another scale set needs. Auto reserves zero slots in advance. An integer
keeps the fixed idle count, with zero as the default.

Use the `provider` TOML key and `--provider` flag to select Docker or Tart.

## Tart Softnet dependency checks

`net-softnet` is opt-in and requires an executable `softnet` on PATH with setuid-root privileges or passwordless sudo. `validate` and `doctor` check the executable and report privilege guidance without changing host permissions. Failure to start Softnet does not fall back to NAT. Softnet admits the host gateway by default; use `net-softnet-block = "out @host"` to block it, adding explicit DNS allowances if needed.

## Tart clone free-space floor

Set `[tart] clone-min-free-gb` to refuse clones below the specified available GiB on the Tart home filesystem; 0 disables the floor. Each runner start checks before requesting JIT and every actual clone rechecks. Guest inspection reads the config Tart already stores for the image, and clones the image only when that file cannot answer, for example before the image has been pulled. Normal startup reconciles owned orphan VMs before guest inspection; dry run never performs that cleanup. If inspection needs a clone and still cannot make one, startup fails closed. Runtime refusals use existing retry backoff.

The floor never prevents cache reclamation. If it refuses an optional mark-used clone, cleanup logs that protection failed and continues pruning caches, which may require re-pulling a runner image later. Local base VMs and active runner VMs remain outside cache pruning.
