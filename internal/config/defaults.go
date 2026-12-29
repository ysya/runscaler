package config

import (
	"runtime"
	"time"
)

// Default values for configuration fields.
// All flag definitions, config templates, and fallback logic
// should reference these constants instead of hardcoding values.
const (
	DefaultProvider           = "docker"
	DefaultMaxRunners         = 10
	DefaultRunnerImage        = "ghcr.io/actions/actions-runner:latest"
	DefaultRunnerGroup        = "default"
	DefaultDinD               = runtime.GOOS != "windows"
	DefaultTartRunnerDir      = "/Users/admin/actions-runner"
	DefaultTartLinuxRunnerDir = "/home/admin/actions-runner"
	DefaultLogLevel           = "info"
	DefaultLogFormat          = "text"
	DefaultHealthPort         = 8080
	DefaultHealthAddress      = "127.0.0.1"
	DefaultSystemName         = "dockerscaleset"

	// DefaultDrainTimeout covers the longest jobs currently run on these
	// hosts while matching GitLab Runner's documented two-hour graceful-stop
	// budget. Service-manager stop timeouts add a separate one-minute margin.
	DefaultDrainTimeout = 2 * time.Hour

	// DefaultSharedVolumeName is the named Docker volume backing the
	// shared-volume mount when docker.shared-volume-name is unset.
	DefaultSharedVolumeName = "runner-shared"

	// DefaultSharedVolumeCleanupInterval is the period between shared-volume
	// cleanup sweeps when SharedVolumeMaxAge > 0 and no explicit interval is
	// set.
	DefaultSharedVolumeCleanupInterval = 6 * time.Hour

	// DefaultTartCacheCleanup enables Tart OCI/IPSW cache cleanup by default.
	// It acts as a safety net: every `tart pull` accumulates layers under
	// $TART_HOME/cache/, and rolling tags (e.g. :latest) combined with 50–80GB
	// macOS images can fill the disk within a few updates. The sweep only
	// touches caches, never local VMs, so it is safe to leave on.
	DefaultTartCacheCleanup = true

	// DefaultTartCacheMaxAge removes cache entries not accessed within this
	// window. Old layers left behind by an image update stop being accessed and
	// age out naturally. Generous so an image still in active use is never
	// evicted. `tart prune` granularity is whole days; sub-day values floor
	// to 1 day.
	DefaultTartCacheMaxAge = 7 * 24 * time.Hour

	// DefaultTartCacheCleanupInterval is the period between `tart prune` sweeps
	// when cache cleanup is enabled and no explicit interval is set.
	DefaultTartCacheCleanupInterval = 24 * time.Hour

	// DefaultDisableUpdate keeps GitHub from updating the runner binary inside
	// the container or VM. True matches the image-based model: the runner is
	// refreshed by rebuilding the image, and ephemeral runners avoid
	// downloading an update on every job. Allowing updates cannot save an
	// image whose runner version GitHub has retired (see DisableUpdate).
	DefaultDisableUpdate = true

	// DefaultBuildxCleanup is disabled because buildx builders are daemon-global
	// and may belong to workloads outside runner. Dedicated daemons can opt in.
	DefaultBuildxCleanup = false

	// DefaultDockerPrune is disabled because pruning acts on the entire daemon,
	// including objects not created by runner. Operators with a dedicated
	// runner daemon can opt in explicitly.
	DefaultDockerPrune = false

	// DefaultDockerPruneInterval is the period between Docker runtime prune
	// sweeps when the prune is enabled and no explicit interval is set.
	DefaultDockerPruneInterval = 6 * time.Hour

	// DefaultDockerPruneTTL removes stopped containers and dangling images
	// older than this. It is deliberately generous — well beyond any realistic
	// job — so intermediates of an in-progress build are never disrupted.
	DefaultDockerPruneTTL = 24 * time.Hour

	// DefaultDockerBuildCacheMaxAge prunes daemon build cache entries not used
	// within this window. Cache still hit by recurring builds keeps refreshing
	// its last-used time and survives; only abandoned entries age out.
	DefaultDockerBuildCacheMaxAge = 7 * 24 * time.Hour

	// DefaultBuildxCleanupTTL removes buildx builders older than this. It is
	// deliberately generous — well beyond any realistic build — so a sweep
	// never disrupts an in-progress build.
	DefaultBuildxCleanupTTL = 24 * time.Hour

	// DefaultBuildxCleanupInterval is the period between buildx cleanup sweeps.
	DefaultBuildxCleanupInterval = 6 * time.Hour

	// DefaultDiskGuard enables the disk guard on Unix. Safe to leave on
	// because its tier ladder only acts under real disk pressure (a
	// filesystem below min-free) and its budget pass only touches stores the
	// operator gave an explicit budget — it is not a routine sweeper running
	// on a timer regardless of need. It deliberately does NOT respect a
	// store's own Enabled(), which gates only that store's routine cleanup
	// (prune/buildx-cleanup default off and max-tier defaults to 3, so a
	// guard that honored Enabled() would ship
	// unable to reclaim anything). A host whose disk runner does not own
	// opts out with `[disk] guard = false`, not by disabling individual
	// stores.
	DefaultDiskGuard = runtime.GOOS != "windows"
	// DefaultDiskMinFree is the free-space level that triggers reclamation.
	DefaultDiskMinFree = "10%"
	// DefaultDiskTargetFree is the level reclamation aims to restore.
	DefaultDiskTargetFree = "20%"
	// DefaultDiskGuardInterval is the period between guard sweeps.
	DefaultDiskGuardInterval = time.Hour
	// DefaultDiskMaxTier stops short of pruning the entire Docker build cache — that makes
	// the next build cold, so it requires an explicit opt-in.
	DefaultDiskMaxTier = 3

	// Startup retries: the first failed start waits 2.5–5s, doubling up to
	// DefaultRetryMax, and the fifth consecutive failure enters a
	// five-minute cooldown. See RetryConfig.
	DefaultRetryInitial       = 5 * time.Second
	DefaultRetryMax           = time.Minute
	DefaultRetryCooldownAfter = 5
	DefaultRetryCooldown      = 5 * time.Minute

	// DefaultSweepMode leaves the leaked-registration sweep off: it deletes
	// runner registrations on GitHub, so an operator opts in, first with
	// "log" to see what it would remove.
	DefaultSweepMode = SweepModeOff
	// DefaultSweepInterval is the period between leaked-registration sweeps.
	// Each sweep lists the scale set's runner group, which costs GitHub API
	// quota that the listener shares, so it is slow on purpose.
	DefaultSweepInterval = 10 * time.Minute
	// MinSweepInterval is the shortest registration-sweep-interval accepted.
	MinSweepInterval = time.Minute

	// DefaultReadyTimeout bounds how long a new runner may take to report
	// "Listening for Jobs" before its start counts as failed.
	DefaultReadyTimeout = 5 * time.Minute
)

// MaxMacOSVMsPerHost is Apple's limit on concurrently running macOS guests
// per host. Linux Tart guests do not consume this limit.
const MaxMacOSVMsPerHost = 2
