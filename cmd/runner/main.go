package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/google/uuid"
	dockerclient "github.com/moby/moby/client"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/ysya/runscaler/internal/actionscache"
	"github.com/ysya/runscaler/internal/backoff"
	"github.com/ysya/runscaler/internal/cachestore"
	"github.com/ysya/runscaler/internal/capacity"
	"github.com/ysya/runscaler/internal/config"
	"github.com/ysya/runscaler/internal/controller"
	"github.com/ysya/runscaler/internal/health"
	runnerlock "github.com/ysya/runscaler/internal/lock"
	"github.com/ysya/runscaler/internal/metrics"
	"github.com/ysya/runscaler/internal/provider"
	"github.com/ysya/runscaler/internal/regsweep"
	"github.com/ysya/runscaler/internal/versioncheck"
)

var (
	version = "dev"
	commit  = ""
	date    = ""
)

func init() {
	// Persistent flags — available to all subcommands
	cmd.PersistentFlags().String("config", "", "Path to config file (TOML)")

	flags := runCommand.Flags()

	// Per-scaleset (also used by flat single mode)
	flags.String("url", "", "Registration URL (e.g. https://github.com/org)")
	flags.String("name", "", "Name of the scale set (also used as runs-on label)")
	flags.String("token", "", "Personal access token")
	registerGitHubAppFlags(flags)
	flags.Int("max-runners", config.DefaultMaxRunners, "Maximum number of runners")
	flags.String("min-runners", "0", "Minimum idle runners, or auto for one temporary spare")
	flags.StringSlice("labels", nil, "Runner labels (comma-separated)")
	flags.String("runner-group", config.DefaultRunnerGroup, "Runner group name")
	flags.String("runner-image", config.DefaultRunnerImage, "Docker image for runners")
	flags.String("provider", config.DefaultProvider, "Instance provider (docker or tart)")

	// Docker provider
	flags.String("docker-socket", config.DefaultDockerSocket, "Path to Docker socket")
	flags.Bool("dind", config.DefaultDinD, "Share the host Docker socket with runners (legacy default; see --docker-daemon-mode)")
	registerDockerDaemonFlags(flags)
	flags.String("shared-volume", "", "Shared Docker volume mounted into all runners (container path, e.g. /shared)")
	flags.Int("docker-memory", 0, "Memory limit in MB for each Docker runner container (0 = unlimited)")
	flags.Int("docker-cpu", 0, "CPU cores for each Docker runner container (0 = unlimited)")
	flags.String("docker-platform", "", "Force container platform (e.g. linux/amd64)")
	flags.String("docker-isolation", "", "Windows container isolation (hyperv)")

	// Tart provider
	flags.String("tart-runner-dir", "", "Runner binary path inside VM")
	flags.Int("tart-cpu", 0, "Number of CPU cores for each VM (0 = use image default)")
	flags.Int("tart-memory", 0, "Memory in MB for each VM (0 = use image default)")
	flags.String("tart-net-bridged", "", "Host interface to bridge each VM to instead of Tart's NAT (e.g. en0)")
	flags.Bool("tart-net-softnet", false, "Boot each VM with Tart's Softnet isolation (tart run --net-softnet)")
	flags.String("tart-net-softnet-allow", "", "Softnet allow rules passed to tart run --net-softnet-allow (requires --tart-net-softnet)")
	flags.String("tart-net-softnet-block", "", "Softnet block rules passed to tart run --net-softnet-block, e.g. \"out @host\" (requires --tart-net-softnet)")
	flags.Int("tart-clone-min-free-gb", 0, "Refuse to clone a VM while TART_HOME's filesystem has fewer GiB free (0 = no floor)")

	// Leaked-registration sweep
	flags.String("registration-sweep-mode", config.DefaultSweepMode, "Sweep of leaked JIT runner registrations (off, log, remove); org scale sets only")
	flags.Duration("registration-sweep-interval", config.DefaultSweepInterval, "Period between leaked-registration sweeps (at least 1m)")

	// Global
	flags.String("log-level", config.DefaultLogLevel, "Log level (debug, info, warn, error)")
	flags.String("log-format", config.DefaultLogFormat, "Log format (text, json)")
	flags.Int("concurrent", 0, "Maximum runner instances across all scale sets (0 = sum of max-runners)")

	// Operational
	flags.Bool("dry-run", false, "Validate everything without starting listeners")
	flags.Int("health-port", config.DefaultHealthPort, "Health check HTTP port (0 to disable)")
	flags.String("health-address", config.DefaultHealthAddress, "Health check listen address")

	// Bind flags to viper keys explicitly.
	// Flat keys (flag name == viper key):
	viper.BindPFlag("url", flags.Lookup("url"))
	viper.BindPFlag("name", flags.Lookup("name"))
	viper.BindPFlag("token", flags.Lookup("token"))
	viper.BindPFlag("max-runners", flags.Lookup("max-runners"))
	viper.BindPFlag("min-runners", flags.Lookup("min-runners"))
	viper.BindPFlag("labels", flags.Lookup("labels"))
	viper.BindPFlag("runner-group", flags.Lookup("runner-group"))
	viper.BindPFlag("runner-image", flags.Lookup("runner-image"))
	viper.BindPFlag("log-level", flags.Lookup("log-level"))
	viper.BindPFlag("log-format", flags.Lookup("log-format"))
	viper.BindPFlag("concurrent", flags.Lookup("concurrent"))
	viper.BindPFlag("dry-run", flags.Lookup("dry-run"))
	viper.BindPFlag("health-port", flags.Lookup("health-port"))
	viper.BindPFlag("health-address", flags.Lookup("health-address"))
	viper.BindPFlag("registration-sweep-mode", flags.Lookup("registration-sweep-mode"))
	viper.BindPFlag("registration-sweep-interval", flags.Lookup("registration-sweep-interval"))

	// Nested keys (flag name → nested viper key for provider sub-structs):
	viper.BindPFlag("docker.socket", flags.Lookup("docker-socket"))
	viper.BindPFlag("docker.dind", flags.Lookup("dind"))
	viper.BindPFlag("docker.shared-volume", flags.Lookup("shared-volume"))
	viper.BindPFlag("docker.memory", flags.Lookup("docker-memory"))
	viper.BindPFlag("docker.cpu", flags.Lookup("docker-cpu"))
	viper.BindPFlag("docker.platform", flags.Lookup("docker-platform"))
	viper.BindPFlag("docker.isolation", flags.Lookup("docker-isolation"))
	viper.BindPFlag("tart.runner-dir", flags.Lookup("tart-runner-dir"))
	viper.BindPFlag("tart.cpu", flags.Lookup("tart-cpu"))
	viper.BindPFlag("tart.memory", flags.Lookup("tart-memory"))
	viper.BindPFlag("tart.net-bridged", flags.Lookup("tart-net-bridged"))
	viper.BindPFlag("tart.net-softnet", flags.Lookup("tart-net-softnet"))
	viper.BindPFlag("tart.net-softnet-allow", flags.Lookup("tart-net-softnet-allow"))
	viper.BindPFlag("tart.net-softnet-block", flags.Lookup("tart-net-softnet-block"))
	viper.BindPFlag("tart.clone-min-free-gb", flags.Lookup("tart-clone-min-free-gb"))

	// Register subcommands
	cmd.AddCommand(validateCmd, statusCmd, versionCmd, runCommand)
	if runtime.GOOS != "windows" {
		cmd.AddCommand(doctorCmd, serviceCmd, cacheCmd)
	} else {
		flags.VisitAll(func(flag *pflag.Flag) {
			if strings.HasPrefix(flag.Name, "tart-") || strings.HasPrefix(flag.Name, "dind") ||
				flag.Name == "docker-socket" || flag.Name == "shared-volume" {
				flag.Hidden = true
			}
		})
		flags.Lookup("docker-platform").Usage = "Windows container platform (windows/amd64)"
		flags.Lookup("docker-daemon-mode").Usage = "Docker daemon access (none)"
		flags.Lookup("provider").Usage = "Instance provider (docker)"
		cmd.Long = "Run ephemeral GitHub Actions runners in Hyper-V isolated Windows containers (x64 preview)."
		cmd.Example = "  runner validate --preflight --config config.toml\n  runner run --config config.toml"
		runCommand.Example = "  runner run --config config.toml"
	}
}

func main() {
	ensureHomebrewPath()
	os.Exit(execute(cmd, os.Stderr))
}

// execute runs root and returns the exit status. Root silences Cobra's own
// error output, so this is the one place a failure is reported.
func execute(root *cobra.Command, stderr io.Writer) int {
	if err := root.Execute(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// startManager loads config, sets up signal handling, and runs the runner manager.
// Used by `runner run`. var (not func) so
// tests can stub it.
var startManager = func(cmd *cobra.Command) error {
	// Runtime failures are not usage errors; the full flag list buried the
	// actual cause in service logs.
	cmd.SilenceUsage = true
	if err := refuseDarwinRoot(runtime.GOOS, os.Geteuid(), "run runner", pathExists); err != nil {
		return err
	}

	cfg, err := loadConfig(cmd)
	if err != nil {
		return err
	}

	releaseLock, err := runnerlock.Acquire(runnerlock.DefaultPath, runnerlock.Info{
		PID:        os.Getpid(),
		StartedAt:  time.Now(),
		ConfigPath: viper.ConfigFileUsed(),
	})
	if err != nil {
		return explainLockError(err, currentServiceFixCommand())
	}
	defer releaseLock()

	runCtx, cancelRun := context.WithCancel(cmd.Context())
	defer cancelRun()

	drain := make(chan struct{})
	sigCh := make(chan os.Signal, 3)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	defer signal.Stop(sigCh)

	signalCtx, stopSignals := context.WithCancel(cmd.Context())
	defer stopSignals()
	go handleShutdownSignals(signalCtx, sigCh, func() { close(drain) }, cancelRun, func() {
		fmt.Fprintln(os.Stderr, "\nForce exit")
		os.Exit(1)
	})

	return runManager(runCtx, cfg, drain)
}

// explainLockError adds the operator action to lock failures that have one.
func explainLockError(err error, fix string) error {
	switch {
	case errors.Is(err, runnerlock.ErrAlreadyRunning):
		return fmt.Errorf("%w\n\n  Only one runner may run per machine.\n  To manage multiple organizations, use multiple [[scaleset]] entries in one config", err)
	case errors.Is(err, syscall.EROFS):
		// A binary update cannot rewrite an installed unit, and system units
		// from older releases keep /tmp read-only under ProtectSystem=strict.
		return fmt.Errorf("%w\n\n  The service sandbox keeps /tmp read-only (a unit from an older release). Regenerate it:\n    %s", err, fix)
	default:
		return err
	}
}

// handleShutdownSignals implements the three-stage shutdown sequence.
// SIGINT means stop now by terminal convention. SIGTERM and SIGQUIT request
// a drain; a second signal cancels normal work immediately, and a third
// bypasses cleanup entirely. forceExit is injected so the sequence is
// testable without terminating the test process.
func handleShutdownSignals(ctx context.Context, signals <-chan os.Signal, requestDrain, cancelRun, forceExit func()) {
	next := func() (os.Signal, bool) {
		select {
		case <-ctx.Done():
			return nil, false
		case sig, ok := <-signals:
			return sig, ok
		}
	}

	first, ok := next()
	if !ok {
		return
	}
	if first == os.Interrupt {
		cancelRun()
	} else {
		requestDrain()
	}

	if _, ok := next(); !ok {
		return
	}
	cancelRun()

	if _, ok := next(); !ok {
		return
	}
	forceExit()
}

var cmd = &cobra.Command{
	Use:     "runner",
	Version: version,
	Short:   "GitHub Actions Runner Manager",
	Long: `Dynamically scales GitHub Actions self-hosted runners as Docker containers
or Tart VMs using the actions/scaleset library. Runners are ephemeral — each
handles one job and is removed upon completion.

Supports multiple scale sets via [[scaleset]] entries in TOML config,
or a single scale set via 'runner run' CLI flags.`,
	Example: `  # Build config.toml at https://runscaler.ysya.dev/configure/
  runner validate --config config.toml   # Verify configuration
  runner run --config config.toml        # Start scaling

  # Using CLI flags
  runner run --url https://github.com/org --name my-runners --token ghp_xxx`,
	// execute prints a returned error once; Cobra's own copy would repeat it.
	SilenceErrors: true,
	// Cobra parses flags and checks arguments before this hook, so those
	// mistakes still print usage. A later error is a runtime failure, and the
	// flag list would bury its cause. Cobra checks required flags and flag
	// groups after this hook, and a subcommand's own PersistentPreRun
	// replaces it.
	PersistentPreRun: func(c *cobra.Command, _ []string) {
		c.SilenceUsage = true
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

var runCommand = &cobra.Command{
	Use:   "run [flags]",
	Short: "Start scaling (run the listener in the foreground)",
	Long: `Connect to GitHub, create or reuse the runner scale set(s), and listen for
jobs — scaling runners up and down until interrupted.`,
	Example: `  runner run --config config.toml
  runner run --url https://github.com/org --name my-runners --token ghp_xxx
  runner run --dry-run --config config.toml`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return startManager(cmd)
	},
}

func runManager(ctx context.Context, cfg config.Config, drain <-chan struct{}) error {
	if err := cfg.ValidateGlobal(); err != nil {
		return fmt.Errorf("invalid global configuration: %w", err)
	}
	logFile, openedLog := openManagerLog(cfg)
	if logFile != nil {
		defer func() { _ = logFile.Close() }()
	}
	console := logConsole(stdoutIsDevNull(), logFile != nil)
	logger := config.NewLoggerWithWriter(cfg.LogLevel, cfg.LogFormat, console, logFile)
	diagnosticStore := openDiagnostics(cfg, openedLog, logger)

	// Unknown config keys are warnings at startup and errors in runner validate.
	for _, w := range cfg.Warnings {
		logger.Warn(w)
	}
	if runtime.GOOS != "windows" {
		warnOutdatedService(logger, cfg.EffectiveDrainTimeout())
	}

	scaleSets := cfg.ResolveScaleSets()
	if err := checkScaleSets(cfg, scaleSets); err != nil {
		return err
	}

	// Check which instance providers are needed.
	needsDocker := false
	needsTart := false
	for _, ss := range scaleSets {
		if ss.IsTart() {
			needsTart = true
		} else {
			needsDocker = true
		}
	}
	// Create one Docker client per configured socket. Per-scale-set socket
	// overrides are first-class; silently routing them all through the top-level
	// default can launch privileged jobs on the wrong daemon.
	dockerClients := make(map[string]*dockerclient.Client)
	defer func() {
		for _, client := range dockerClients {
			_ = client.Close()
		}
	}()
	if needsDocker {
		for _, ss := range scaleSets {
			if ss.IsTart() || dockerClients[ss.Docker.Socket] != nil {
				continue
			}
			client, err := newDockerClient(ss.Docker.Socket)
			if err != nil {
				return fmt.Errorf("failed to create Docker client for %s: %w", ss.Docker.Socket, err)
			}
			ping, err := client.Ping(ctx, dockerclient.PingOptions{NegotiateAPIVersion: true})
			if err != nil {
				_ = client.Close()
				if runtime.GOOS == "windows" {
					return fmt.Errorf("cannot connect to the local Docker engine at %s, check Windows containers mode and named pipe access: %w", ss.Docker.Socket, err)
				}
				return fmt.Errorf("cannot connect to Docker at %s: %w\n\n"+
					"  Possible fixes:\n"+
					"  1. Ensure Docker is running\n"+
					"  2. Add your user to the docker group: sudo usermod -aG docker $USER\n"+
					"  3. Re-login or run: newgrp docker\n"+
					"  4. Or check the docker socket path in your config",
					ss.Docker.Socket, err)
			}
			if err := checkDockerEngine(ping, client.ClientVersion(), runtime.GOOS); err != nil {
				_ = client.Close()
				return fmt.Errorf("docker at %s: %w", ss.Docker.Socket, err)
			}
			dockerClients[ss.Docker.Socket] = client
		}
	}

	// One coordinator is shared by every Tart scale set so MAC slots and the
	// Apple two-VM limit are host-wide rather than reset per scale set.
	var tartCoordinator *provider.TartHostCoordinator
	// Verify Tart binary exists if any scale set uses the Tart provider.
	if needsTart {
		tartCoordinator = provider.NewTartHostCoordinator(config.MaxMacOSVMsPerHost)
		if _, err := exec.LookPath("tart"); err != nil {
			return fmt.Errorf("tart binary not found in PATH: %w\n\n"+
				"  Install Tart: brew install openai/tools/tart", err)
		}
		if err := checkTartSoftnetForRun(scaleSets, logger); err != nil {
			return err
		}
		logger.Info("Tart provider enabled")

	}
	if !cfg.DryRun {
		// The machine-wide lock is acquired by startManager before runManager is called,
		// so resources created by runner but still present now belong to a dead
		// previous process. Reconcile them before any new scale set can start.
		// Dry runs skip this block because cleanup is destructive.
		var tartHomes []string
		var workspaceRoots []string
		for _, ss := range scaleSets {
			if ss.IsTart() {
				tartHomes = append(tartHomes, ss.Tart.Home)
			} else if ss.Docker.WorkspaceRoot != "" {
				workspaceRoots = append(workspaceRoots, ss.Docker.WorkspaceRoot)
			}
		}
		if runtime.GOOS == "windows" {
			for _, client := range dockerClients {
				if err := provider.ReconcileHyperVRunners(ctx, client); err != nil {
					return fmt.Errorf("clean up Hyper-V runners: %w", err)
				}
			}
		} else {
			reconcileOrphans(ctx, dockerClients, tartHomes, logger, workspaceRoots...)
		}

	}

	runtimes := newScaleSetRuntimes(scaleSets, runtimeBackends{dockerClients: dockerClients, dockerPulls: provider.NewDockerImagePullCoordinator(), tartHost: tartCoordinator})
	pullOutput := io.Writer(os.Stdout)
	if logFile != nil {
		pullOutput = io.MultiWriter(os.Stdout, logFile)
	}
	if err := prepareRunnerImages(ctx, scaleSets,
		func(ctx context.Context, ss config.ScaleSetConfig) error {
			return pullDockerRunnerImage(ctx, ss, dockerClients, pullOutput, logger)
		},
		func(ctx context.Context, ss config.ScaleSetConfig) error {
			return ensureTartRunnerImage(ctx, ss, logger)
		}); err != nil {
		return err
	}

	cloneFloors := tartCloneFloors(scaleSets)
	detect := func(ctx context.Context, home, image string) (provider.TartGuest, error) {
		return provider.DetectTartGuest(ctx, provider.TartCommandRunner(home), home, image, cloneFloors[home])
	}
	if err := detectTartGuests(ctx, runtimes, detect, logger); err != nil {
		return err
	}
	if problems := applyTartGuestLimits(runtimes, logger); len(problems) > 0 {
		return errors.Join(problems...)
	}

	if cfg.DryRun {
		logger.Info("Dry run complete — configuration and connectivity are valid",
			slog.Int("scaleSetCount", len(scaleSets)),
		)
		return nil
	}

	// Keep the local Results receiver available until every scale set finishes
	// draining. Its separate listener has no streaming write timeout.
	var nativeCache *actionscache.Service
	if cfg.ActionsCache.Enabled {
		var err error
		nativeCache, err = actionscache.NewService(cfg.ActionsCache, logger)
		if err != nil {
			return fmt.Errorf("native cache startup: %w", err)
		}
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := nativeCache.Shutdown(shutdownCtx); err != nil {
				logger.Error("Native cache shutdown failed", slog.Any("error", err))
			}
		}()
		if err := nativeCache.Start(ctx); err != nil {
			return fmt.Errorf("native cache startup: %w", err)
		}
		logger.Info("Native Actions cache started", slog.String("address", cfg.ActionsCache.ListenAddress))
	}

	// Start health check server
	var healthServer *health.HealthServer
	if cfg.HealthPort > 0 {
		healthServer = health.NewHealthServer(cfg.HealthPort, version, logger)
		if nativeCache != nil {
			healthServer.SetCacheProvider(func() health.CacheStatus {
				status := nativeCache.Status()
				return health.CacheStatus{Enabled: true, Ready: status.Ready, Degraded: status.Degraded, Entries: status.Entries, Bytes: status.Bytes, RetentionTargetBytes: cfg.ActionsCache.MaxSizeBytes}
			})
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(cfg.HealthAddress, fmt.Sprintf("%d", cfg.HealthPort)))
		if err != nil {
			return fmt.Errorf("failed to start health server on port %d: %w", cfg.HealthPort, err)
		}
		go func() {
			if err := healthServer.Serve(ln); err != nil && err != http.ErrServerClosed {
				logger.Error("Health server error", slog.Any("error", err))
			}
		}()
		defer func() { _ = healthServer.Shutdown(context.WithoutCancel(ctx)) }()
		logger.Info("Health check server started", slog.String("address", cfg.HealthAddress), slog.Int("port", cfg.HealthPort))
	}

	// Build every cachestore.CacheStore exactly once — keyed by socket (and,
	// for Tart, by TART_HOME) rather than flattened up front, so the
	// sweepers below can address a specific store directly instead of
	// searching a flat list by Name() (not socket-qualified — see
	// dockerSocketStores' doc comment — so ambiguous once more than one
	// Docker socket is configured). Both the sweepers and the disk guard
	// reclaim through these exact same instances: constructing them twice
	// (once for the guard's flat list, once more for sweeper-wiring) would
	// also log every "Conflicting ... settings" warning twice at
	// startup. buildCacheStores (used by callers outside runManager(),
	// e.g. `runner cache`) is intentionally not called here for the same
	// reason.
	//
	// Cleanup ownership is per daemon. Group scale sets so distinct sockets
	// never share a client or a global-daemon sweeper.
	dockerSets := groupDockerScaleSets(scaleSets)
	storesBySocket := make(map[string]dockerSocketStores, len(dockerSets))
	for socket, sets := range dockerSets {
		if sets[0].Docker.Isolation == config.HyperVIsolation {
			continue
		}
		storesBySocket[socket] = dockerCacheStoresForSocket(sets, dockerClients[socket], logger)
	}
	tartTargets := tartCacheStores(scaleSets, logger)

	var cacheStores []cachestore.CacheStore
	for _, socketStores := range storesBySocket {
		cacheStores = append(cacheStores, socketStores.flatten()...)
		startSharedVolumeCleanup(ctx, socketStores.sharedVolume, logger)
		startBuildxCleanup(ctx, socketStores, logger)
		startDockerPrune(ctx, socketStores, logger)
	}
	for _, t := range tartTargets {
		cacheStores = append(cacheStores, t.store)
	}

	// Wire the health endpoint's disk section to the same cacheStores set
	// the guard reclaims from — statfs only, never Measure (see
	// health.DiskStatus's doc comment: /healthz can be polled, so this must
	// stay cheap on every call, unlike 'runner cache').
	if healthServer != nil {
		healthServer.SetDiskProvider(func() []health.DiskStatus { return diskStatusesFor(cacheStores) })
	}

	// Start periodic Tart cache cleanup (one sweeper per unique TART_HOME, so
	// scalesets sharing a TART_HOME share a sweeper and won't race).
	startTartCacheCleanup(ctx, tartTargets, logger)

	// Start the periodic disk-pressure guard over every store built above.
	// The same *diskguard.Guard is threaded into each scale set below as
	// its pre-job-start check (see runScaleSetController, controller.WithDiskChecker)
	// instead of constructing a second one.
	guard := startDiskGuard(ctx, cacheStores, cfg, logger)
	capacityLimit := effectiveConcurrent(cfg, runtimes)
	capacityBroker := capacity.NewBroker(capacityLimit)
	registerCapacity(capacityBroker, runtimes)
	if healthServer != nil {
		healthServer.SetCapacityProvider(func() health.CapacityStatus {
			return health.CapacityStatus{Limit: capacityBroker.Limit(), InUse: capacityBroker.InUse()}
		})
	}

	logger.Info("Starting scale sets",
		slog.Int("count", len(scaleSets)),
		slog.Int("concurrent", capacityLimit),
	)

	// The Windows preview is distributed independently of Unix releases.
	if runtime.GOOS != "windows" {
		go func() {
			release, err := versioncheck.Latest(ctx)
			if err != nil {
				return
			}
			if versioncheck.IsNewer(version, release.TagName) {
				logAvailableUpdate(logger, version, release.TagName)
			}
		}()
	}

	// Run each scale set in its own goroutine
	var wg sync.WaitGroup
	errs := make(chan error, len(scaleSets)+1)
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var cacheMonitorDone <-chan struct{}
	if nativeCache != nil {
		cacheMonitorDone = watchNativeCacheFailure(runCtx, nativeCache.Failures(), cancelRun, errs)
	}

	deps := managerDeps{drain: drain, drainTimeout: cfg.EffectiveDrainTimeout(), health: healthServer, guard: guard, diagnostics: diagnosticStore, captureLogs: cfg.Diagnostics.CaptureLogs}
	for _, rt := range runtimes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rt.logger = config.NewScaleSetLoggerWithWriter(cfg.LogLevel, cfg.LogFormat, rt.config.ScaleSetName, rt.index, console, logFile)
			if err := runScaleSetController(runCtx, deps, rt); err != nil {
				errs <- fmt.Errorf("scaleset %q: %w", rt.config.ScaleSetName, err)
				cancelRun()
			}
		}()
	}

	wg.Wait()
	cancelRun()
	if cacheMonitorDone != nil {
		<-cacheMonitorDone
	}
	close(errs)

	// Nothing is reclaimed here at exit, by design. Every store has a
	// lifecycle that outlives this process: the shared volume holds handoff
	// data for runs still in flight across a restart, and images and build
	// cache belong to the daemon.
	// Reclamation belongs to the periodic sweepers and the disk guard
	// above, which is also what keeps a self-update from deleting anything
	// a workflow is mid-way through using.

	// Collect errors
	var errsSlice []error
	for err := range errs {
		errsSlice = append(errsSlice, err)
	}
	if len(errsSlice) > 0 {
		return errors.Join(errsSlice...)
	}
	return nil
}

func watchNativeCacheFailure(ctx context.Context, failures <-chan error, cancelRun context.CancelFunc, errs chan<- error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case err, ok := <-failures:
			if ok && err != nil {
				errs <- fmt.Errorf("native cache listener: %w", err)
				cancelRun()
			}
		case <-ctx.Done():
		}
	}()
	return done
}

// runScaleSetController manages the lifecycle of a single scale set. deps.guard is the
// shared disk-pressure guard built once in runManager() (nil when the disk guard
// is disabled); it is wired into this ScaleSetController as its
// pre-job-start check, see controller.WithDiskChecker below.
func runScaleSetController(ctx context.Context, deps managerDeps, rt *scaleSetRuntime) error {
	// Create scaleset client
	scalesetClient, err := rt.config.NewScalesetClient(rt.logger)
	if err != nil {
		return fmt.Errorf("failed to create scaleset client: %w", err)
	}

	// The scale set is registered once and kept across restarts (see
	// ensureScaleSet), so it is deliberately not deleted on exit.
	scaleSet, err := ensureScaleSet(ctx, scalesetClient, rt.config, rt.logger)
	if err != nil {
		return err
	}

	// Set user agent info
	scalesetClient.SetSystemInfo(config.NewSystemInfo(scaleSet.ID, version))

	// deps.guard is a *diskguard.Guard; only wrap it into the controller.DiskChecker
	// option when non-nil so a disabled guard doesn't become a non-nil
	// interface holding a nil pointer (which would panic the first time
	// startInstance called NeedsReclaim on it).
	var controllerOpts []controller.Option
	if deps.guard != nil {
		controllerOpts = append(controllerOpts, controller.WithDiskChecker(deps.guard))
	}
	controllerOpts = append(controllerOpts, controller.WithCapacityAllocator(rt.capacity))
	controllerOpts = append(controllerOpts, controller.WithDiagnostics(deps.diagnostics, rt.config.ScaleSetName, rt.config.Provider, rt.config.Token), controller.WithRetry(rt.config.EffectiveRetry()))

	// The sweeper exists before the controller so that the controller can
	// notify it of start failures. It reads controller state only from its
	// own goroutine, which starts after s is assigned.
	var s *controller.ScaleSetController
	sweeper, err := newRegistrationSweeper(rt.config, scalesetClient, scalesetClient, scaleSet.ID,
		regsweep.LocalRunnersFunc(func(name string) bool { return s.HasRunner(name) }), rt.logger)
	if err != nil {
		return fmt.Errorf("registration sweep: %w", err)
	}
	if sweeper != nil {
		controllerOpts = append(controllerOpts, controller.WithStartFailureNotifier(sweeper.Trigger))
	}
	if rt.config.MinRunners.Auto {
		controllerOpts = append(controllerOpts, controller.WithAutoMinRunners())
	}
	// Create the instance provider once; it persists across reconnections.
	instanceProvider := rt.newProvider(deps)
	s = controller.NewScaleSetController(scaleSet.ID, rt.config.MinRunners.Fixed, rt.maxRunners, instanceProvider, scalesetClient, rt.logger, controllerOpts...)
	defer s.Shutdown(context.WithoutCancel(ctx))
	if sweeper != nil {
		// Deferred after Shutdown, so it runs first: Shutdown removes
		// instances without deregistering them, and no sweep may run
		// against that emptied state.
		defer startRegistrationSweep(ctx, sweeper)()
	}

	// The listener must keep delivering JobCompleted messages while Drain
	// waits. Only cancel its context after Drain returns (or immediately when
	// draining is explicitly disabled); otherwise busy runners can never reach
	// zero and every graceful stop degenerates into a timeout.
	listenCtx, cancelListen := context.WithCancel(ctx)
	defer cancelListen()
	go watchScaleSetDrain(listenCtx, deps.drain, deps.drainTimeout, s, cancelListen, rt.logger)

	if rt.config.Docker.SharedVolume != "" {
		rt.logger.Info("Shared volume enabled",
			slog.String("path", rt.config.Docker.SharedVolume),
			slog.String("docker_daemon_mode", rt.config.DockerDaemonMode()),
		)
	}

	// Metrics recorder for this scale set
	recorder := &metrics.Recorder{}

	// Register with health server
	if deps.health != nil {
		deps.health.RegisterController(rt.config.ScaleSetName, s)
		deps.health.RegisterMetrics(rt.config.ScaleSetName, recorder)
		defer deps.health.UnregisterController(rt.config.ScaleSetName)
	}

	// Session ID for message session
	hostname, err := os.Hostname()
	if err != nil {
		hostname = uuid.NewString()
	}
	sessionID := fmt.Sprintf("%s-%s", hostname, rt.config.ScaleSetName)

	// Recreate the session and listener on transient failures.
	return keepListening(listenCtx, rt.config.ScaleSetName, deps.health, rt.logger, func(onReady func()) error {
		rt.logger.Info("Listening for jobs",
			slog.Int("maxRunners", rt.maxRunners),
			slog.Any("minRunners", rt.config.MinRunners.ConfigValue()),
		)
		return listenOnce(listenCtx, scalesetClient, scaleSet.ID, sessionID, rt.maxRunners, s, recorder, rt.logger, onReady)
	})
}

// keepListening runs listen until ctx ends, reconnecting after a backoff each
// time it fails. It publishes the connection state of the scale set called
// name to status, which may be nil; listen calls onReady once it is connected.
func keepListening(ctx context.Context, name string, status *health.HealthServer, logger *slog.Logger, listen func(onReady func()) error) error {
	var reconnect listenerBackoff

	for {
		listenStart := time.Now()
		if status != nil {
			status.MarkDisconnected(name, "connecting")
		}
		listenErr := listen(func() {
			if status != nil {
				status.MarkConnected(name)
			}
		})
		if ctx.Err() != nil || errors.Is(listenErr, context.Canceled) {
			// Clean exit: the parent context was canceled (SIGTERM/SIGINT or
			// another scale set encountered a permanent failure).
			return nil
		}
		if listenErr == nil {
			return fmt.Errorf("listener stopped unexpectedly")
		}

		// A listener that stayed connected for a while failed afresh, so the
		// ramp starts over and the reconnect is quick.
		delay := reconnect.next(time.Since(listenStart), listenErr)
		logger.Warn("Listener disconnected, will reconnect",
			slog.Any("error", listenErr),
			slog.Duration("backoff", delay),
		)
		if status != nil {
			status.MarkDisconnected(name, listenerDisconnectReason(listenErr))
		}
		if backoff.Sleep(ctx, delay) != nil {
			return nil
		}
	}
}

// Listener reconnects: 5s doubling to a minute, starting over once a
// connection has stayed up longer than the cap. After a rate limit the wait
// is at least what GitHub asked for, a minute when it gave no usable wait,
// and at most an hour.
const (
	listenerReconnectInitial = 5 * time.Second
	listenerReconnectMax     = time.Minute
	listenerRateLimitDefault = time.Minute
	listenerRateLimitMax     = time.Hour
)

type listenerBackoff struct{ failures int }

// listenerDisconnectReason is what /healthz and runner status show for a
// listener that failed with err. /healthz can be reachable from the network,
// so it gets safeAPIError's category; the full error stays in the log.
func listenerDisconnectReason(err error) string {
	return "listener disconnected: " + safeAPIError(err).Error()
}

// next returns how long to wait before reconnecting a listener that had
// been connected for connectedFor and then failed with err.
func (b *listenerBackoff) next(connectedFor time.Duration, err error) time.Duration {
	if connectedFor > listenerReconnectMax {
		b.failures = 0
	}
	b.failures++
	delay := backoff.Exponential(b.failures, listenerReconnectInitial, listenerReconnectMax)
	var rateLimited *scaleset.RateLimitError
	if errors.As(err, &rateLimited) {
		delay = max(delay, rateLimitWait(rateLimited))
	}
	return delay
}

// rateLimitWait is how long GitHub asked runner to stay away. Without a
// usable wait it is a minute, as the SDK advises for secondary limits; the
// cap keeps a bad header from parking the listener indefinitely.
func rateLimitWait(rl *scaleset.RateLimitError) time.Duration {
	if rl.RetryAfter <= 0 {
		return listenerRateLimitDefault
	}
	return min(rl.RetryAfter, listenerRateLimitMax)
}

type drainer interface {
	Drain(context.Context) error
}

// watchScaleSetDrain bridges the process-wide drain broadcast to one controller.
// It deliberately leaves listenCtx alive during Drain so the listener can
// report job completions. Once draining finishes or times out, cancelListen
// ends the listener and runScaleSetController's existing Shutdown defer removes any
// resources that remain.
func watchScaleSetDrain(listenCtx context.Context, drain <-chan struct{}, timeout time.Duration, d drainer, cancelListen context.CancelFunc, logger *slog.Logger) {
	select {
	case <-listenCtx.Done():
		return
	case <-drain:
	}

	if timeout <= 0 {
		logger.Info("Runner drain disabled; stopping immediately")
		cancelListen()
		return
	}

	drainCtx, cancelDrain := context.WithTimeout(listenCtx, timeout)
	err := d.Drain(drainCtx)
	cancelDrain()
	if errors.Is(err, context.DeadlineExceeded) {
		logger.Warn("Runner drain timed out; forcing remaining runners to stop",
			slog.Duration("timeout", timeout))
	} else if err != nil && !errors.Is(err, context.Canceled) {
		logger.Warn("Runner drain ended with an error; forcing remaining runners to stop",
			slog.Any("error", err))
	}
	cancelListen()
}

func groupDockerScaleSets(scaleSets []config.ScaleSetConfig) map[string][]config.ScaleSetConfig {
	grouped := make(map[string][]config.ScaleSetConfig)
	for _, ss := range scaleSets {
		if !ss.IsTart() {
			grouped[ss.Docker.Socket] = append(grouped[ss.Docker.Socket], ss)
		}
	}
	return grouped
}

// checkScaleSets runs the offline checks every scale set must pass before
// runner starts it: each scale set's own settings, the host-wide capacity
// floor, unique names and guest-independent capacity rules. `runner run`, `runner
// validate` and service preparation all call it, so a config that validates
// or installs also starts.
func checkScaleSets(cfg config.Config, scaleSets []config.ScaleSetConfig) error {
	problems := scaleSetProblems(cfg, scaleSets)
	if len(problems) > 0 {
		return problems[0]
	}
	return nil
}

func scaleSetProblems(cfg config.Config, scaleSets []config.ScaleSetConfig) []error {
	var problems []error
	for i := range scaleSets {
		if err := scaleSets[i].ValidateHost(runtime.GOOS, runtime.GOARCH); err != nil {
			problems = append(problems, fmt.Errorf("scaleset[%d] %q: %w", i, scaleSets[i].ScaleSetName, err))
		}
		for _, err := range scaleSets[i].ValidationErrors() {
			problems = append(problems, fmt.Errorf("scaleset[%d] %q: %w", i, scaleSets[i].ScaleSetName, err))
		}
		if scaleSets[i].Provider == config.DefaultProvider && scaleSets[i].Docker.NativeActionsCache {
			if !cfg.ActionsCache.Enabled {
				problems = append(problems, fmt.Errorf("scaleset[%d] %q: docker.native-actions-cache requires actions-cache.enabled", i, scaleSets[i].ScaleSetName))
			}
			if scaleSets[i].Docker.ActionsCacheURL != cfg.ActionsCache.AdvertiseURL {
				problems = append(problems, fmt.Errorf("scaleset[%d] %q: docker.native-actions-cache uses actions-cache.advertise-url; remove docker.actions-cache-url or disable native-actions-cache to select an external receiver", i, scaleSets[i].ScaleSetName))
			}
		}
	}
	if err := cfg.ValidateConcurrent(scaleSets); err != nil {
		problems = append(problems, fmt.Errorf("invalid global capacity: %w", err))
	}
	return append(problems, validateScaleSetCollectionProblems(scaleSets)...)
}

func validateScaleSetCollectionProblems(scaleSets []config.ScaleSetConfig) []error {
	var problems []error
	names := make(map[string]int)
	for i, ss := range scaleSets {
		if prior, ok := names[ss.ScaleSetName]; ok {
			problems = append(problems, fmt.Errorf("scaleset[%d] %q duplicates scaleset[%d] name; names must be unique for lifecycle and health tracking", i, ss.ScaleSetName, prior))
		}
		names[ss.ScaleSetName] = i
	}
	return problems
}

// listenOnce creates a message session and listener, then runs until
// disconnection or context cancellation. Callers retry on transient errors.
func listenOnce(ctx context.Context, client *scaleset.Client, scaleSetID int, sessionID string, maxRunners int, s *controller.ScaleSetController, recorder *metrics.Recorder, logger *slog.Logger, onReady func()) error {
	sessionClient, err := client.MessageSessionClient(ctx, scaleSetID, sessionID)
	if err != nil {
		return fmt.Errorf("failed to create message session: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sessionClient.Close(closeCtx); err != nil {
			logger.Warn("Failed to close message session", slog.Any("error", err))
		}
	}()

	l, err := listener.New(sessionClient, listener.Config{
		ScaleSetID: scaleSetID,
		MaxRunners: maxRunners,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}
	if onReady != nil {
		onReady()
	}

	return l.Run(ctx, controller.NewMessageHandler(sessionClient, s, recorder, logger))
}
