package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"

	"github.com/ysya/runscaler/internal/capacity"
	"github.com/ysya/runscaler/internal/config"
	"github.com/ysya/runscaler/internal/diagnostics"
	"github.com/ysya/runscaler/internal/metrics"
	"github.com/ysya/runscaler/internal/provider"
)

// ScaleSetClient abstracts the GitHub scale-set client methods used by the
// controller.
type ScaleSetClient interface {
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// DiskChecker is the pre-job-start disk-pressure check provision consults
// before generating a JIT config for a new runner. internal/diskguard.Guard
// satisfies it: NeedsReclaim is a cheap per-filesystem statfs (no volume
// walking, no Measure), Sweep does the actual reclaim work when needed.
type DiskChecker interface {
	NeedsReclaim() (bool, error)
	Sweep(ctx context.Context) error
}

// ScaleSetController makes scaling decisions from the listener messages
// MessageHandler passes it and manages runner lifecycle via a pluggable
// InstanceProvider.
type ScaleSetController struct {
	instances       instanceState
	scaleSetID      int
	provider        provider.InstanceProvider
	scalesetClient  ScaleSetClient
	minRunners      int
	maxRunners      int
	logger          *slog.Logger
	desiredMu       sync.Mutex
	desiredRunners  int
	autoMinRunners  bool
	warmUntil       time.Time
	warmTimer       *time.Timer
	desiredRevision uint64
	// pendingCompletions blocks scale-up between JobCompleted and the desired
	// count callback that follows it in the same listener message. Without the
	// barrier, fast cleanup could replace a runner using stale demand.
	pendingCompletions int
	// demandStale is set when a runner exits without a GitHub completion
	// message. Replacing it from the previous desired count can create a
	// permanent surplus runner if a delayed completion belongs to the dead
	// runner, so scaling resumes only after the listener refreshes demand.
	demandStale bool
	diskChecker DiskChecker
	capacity    *capacity.Allocator
	reconcile   chan struct{}
	// cancelAcquire abandons the reconciler's capacity wait when new work is
	// signalled (see acquireCapacity). Guarded by acquireMu.
	acquireMu          sync.Mutex
	cancelAcquire      context.CancelFunc
	workCtx            context.Context
	cancelWork         context.CancelFunc
	workerWG           sync.WaitGroup
	cleanupWG          sync.WaitGroup
	startWG            sync.WaitGroup // the one start in flight; see reconcileOne
	startInFlight      atomic.Bool
	observerWG         sync.WaitGroup
	stopOnce           sync.Once
	draining           atomic.Bool
	runtimeMu          sync.Mutex
	runtime            metrics.RuntimeStatus
	diagnostics        *diagnostics.Store
	diagnosticScaleSet string
	diagnosticProvider string
	diagnosticSecrets  []string
	retryConfig        config.RetryConfig
	retryTimer         *time.Timer
	lastFailureAttempt uint64
	failureGeneration  uint64
	// startFailed notifies recovery after a JIT request or provider start
	// fails. Known registrations remain owned until direct cleanup finishes.
	startFailed          func()
	registrationMu       sync.Mutex
	registrations        map[int]*pendingRegistration
	registrationInFlight bool
}

// Option configures optional ScaleSetController behavior at construction time.
type Option func(*ScaleSetController)

const autoWarmPeriod = 5 * time.Minute

// WithAutoMinRunners prepares one spare during demand and briefly after it ends.
func WithAutoMinRunners() Option {
	return func(s *ScaleSetController) { s.autoMinRunners = true }
}

// WithDiskChecker wires a pre-job-start disk-pressure check into the
// ScaleSetController: provision consults it before starting a
// new runner and reclaims first if free space is low. Omitting this option
// (the default) leaves diskChecker nil, so the check is skipped entirely.
func WithDiskChecker(c DiskChecker) Option {
	return func(s *ScaleSetController) {
		s.diskChecker = c
	}
}

// WithCapacityAllocator shares a process-wide runner limit with other scale
// set controllers. The manager registers every scale set before starting any
// controller so minimum reservations are effective from the beginning.
func WithCapacityAllocator(a *capacity.Allocator) Option {
	return func(s *ScaleSetController) {
		if a != nil {
			s.capacity = a
		}
	}
}

// WithStartFailureNotifier coalesces recovery sweeps after a failed JIT
// request or provider start. Known IDs stay tracked for direct cleanup;
// unknown IDs require recovery discovery. notify must not block.
func WithStartFailureNotifier(notify func()) Option {
	return func(s *ScaleSetController) {
		s.startFailed = notify
	}
}

// NewScaleSetController creates a controller for one GitHub runner scale set.
// See WithDiskChecker for the optional pre-start capacity check.
func NewScaleSetController(scaleSetID, minRunners, maxRunners int, p provider.InstanceProvider, client ScaleSetClient, logger *slog.Logger, opts ...Option) *ScaleSetController {
	privateBroker := capacity.NewBroker(maxRunners)
	s := &ScaleSetController{
		scaleSetID:     scaleSetID,
		provider:       p,
		scalesetClient: client,
		minRunners:     minRunners,
		maxRunners:     maxRunners,
		logger:         logger,
		instances:      newInstanceState(),
		capacity:       privateBroker.Register("standalone", minRunners),
		reconcile:      make(chan struct{}, 1),
		retryConfig:    config.DefaultRetry(),
	}
	for _, opt := range opts {
		opt(s)
	}
	s.workCtx, s.cancelWork = context.WithCancel(context.Background())
	s.workerWG.Add(1)
	go s.reconcileLoop()
	return s
}

// HandleDesiredRunnerCount records the latest demand and wakes the background
// reconciler. Provider and GitHub API I/O never blocks the listener callback.
// Completed runners are removed directly; fresh lower demand also converges
// surplus idle runners without preempting busy jobs.
func (s *ScaleSetController) HandleDesiredRunnerCount(ctx context.Context, count int) (int, error) {
	s.desiredMu.Lock()
	if s.draining.Load() {
		s.desiredMu.Unlock()
		return s.instances.count(), nil
	}
	if err := ctx.Err(); err != nil {
		s.desiredMu.Unlock()
		return s.instances.count(), err
	}
	// Only the transition to zero starts the window. An idle listener can
	// replay the same statistics on every poll.
	if s.autoMinRunners && count == 0 && s.desiredRunners > 0 {
		s.warmUntil = time.Now().Add(autoWarmPeriod)
		if s.warmTimer == nil {
			s.warmTimer = time.AfterFunc(autoWarmPeriod, s.signalReconcile)
		} else {
			s.warmTimer.Reset(autoWarmPeriod)
		}
	}
	s.desiredRunners = count
	s.desiredRevision++
	s.pendingCompletions = 0
	s.demandStale = false
	s.desiredMu.Unlock()
	s.signalReconcile()
	// MessageHandler records this value as desired-runners. Reconciliation is
	// asynchronous, so report the bounded target rather than a timing-dependent
	// snapshot of instances that happen to be ready at callback return.
	return s.DesiredRunnerCount(), nil
}

// HandleJobStarted marks a runner as busy when a job is assigned.
func (s *ScaleSetController) HandleJobStarted(ctx context.Context, jobInfo *scaleset.JobStarted) error {
	s.logger.Debug(
		"Job started",
		slog.Int64("runnerRequestId", jobInfo.RunnerRequestID),
		slog.String("jobId", jobInfo.JobID),
		slog.String("runnerName", jobInfo.RunnerName),
	)
	if !s.instances.markBusy(jobInfo.RunnerName, jobRefFrom(&jobInfo.JobMessageBase)) {
		s.logger.Warn("Job started for unknown runner (already removed?)", slog.String("runnerName", jobInfo.RunnerName))
	} else {
		s.recordWorkSuccessFor(s.instances.attempt(jobInfo.RunnerName))
	}
	return nil
}

// HandleJobCompleted removes the runner after job finishes.
func (s *ScaleSetController) HandleJobCompleted(ctx context.Context, jobInfo *scaleset.JobCompleted) error {
	s.logger.Debug(
		"Job completed",
		slog.Int64("runnerRequestId", jobInfo.RunnerRequestID),
		slog.String("jobId", jobInfo.JobID),
		slog.String("runnerName", jobInfo.RunnerName),
	)

	_, ready, ok := s.instances.markDone(jobInfo.RunnerName, reasonJobCompleted, jobInfo.Result)
	if !ok {
		s.logger.Warn("Job completed for unknown runner (already removed?)", slog.String("runnerName", jobInfo.RunnerName))
		return nil
	}
	s.recordWorkSuccessFor(s.instances.attempt(jobInfo.RunnerName))
	s.desiredMu.Lock()
	s.pendingCompletions++
	s.desiredMu.Unlock()
	if !ready {
		// The provider has started the runner but has not returned its instance
		// ID yet. provision observes the removing phase and
		// completes cleanup.
		return nil
	}
	// Provider cleanup belongs to the background reconciler. The listener
	// acks a message only after it is handled, so blocking here would hold
	// back that ack and every later message. A failed removal is retried by
	// the reconciler, not by redelivering the message.
	s.signalReconcile()
	return nil
}

func (s *ScaleSetController) reconcileLoop() {
	defer s.workerWG.Done()
	for {
		select {
		case <-s.workCtx.Done():
			return
		case <-s.reconcile:
		}

		for s.reconcileOne() {
		}
	}
}

// reconcileOne claims at most one cleanup or starts at most one runner.
// Returning true asks the loop to immediately re-evaluate work; false means it
// should sleep until signalled.
//
// Provider and GitHub I/O never runs on the reconciler. A start can wait in
// the provider for host capacity that only a removal returns, and only the
// reconciler claims removals, so a reconciler that waited for a start could
// wait for itself. Starts stay one at a time per scale set: providers have
// never been asked to start two instances at once, and the start-failure
// backoff counts consecutive failures.
func (s *ScaleSetController) reconcileOne() bool {
	if s.draining.Load() || s.workCtx.Err() != nil {
		return false
	}
	if id, ok := s.claimRegistration(); ok {
		s.cleanupWG.Add(1)
		go func() { defer s.cleanupWG.Done(); s.removeRegistration(s.workCtx, id) }()
		return true
	}
	if name, instanceID, ok := s.instances.claimRemoval(time.Now()); ok {
		s.cleanupWG.Add(1)
		go func() {
			defer s.cleanupWG.Done()
			s.removeClaimedInstance(s.workCtx, name, instanceID)
		}()
		return true
	}
	target, canScale := s.scaleTarget()
	if !canScale {
		return false
	}
	current := s.instances.count()
	if current > target && s.instances.markIdleAboveTarget(target) {
		return true
	}
	if current >= target {
		s.clearSatisfiedRetry(target)
		return false
	}
	if s.startInFlight.Load() {
		return false // it signals the reconciler when it ends
	}
	if !s.retryAllowed() {
		return false
	}

	s.logger.Info("Scaling up runner",
		slog.Int("currentCount", current),
		slog.Int("desiredCount", target),
	)
	lease, err := s.acquireCapacity()
	if err != nil {
		// Abandoned for a signal (or shutdown): the loop picks the signal up,
		// claims any cleanup it announced, and retries the scale-up after.
		return false
	}
	// Demand may have changed while this scale set waited for host capacity.
	target, canScale = s.scaleTarget()
	if s.draining.Load() || !canScale || s.instances.count() >= target || !s.retryAllowed() {
		lease.Release()
		return false
	}
	// Reserve before returning, so the next pass counts this runner.
	start, err := s.reserveStart(lease)
	if err != nil {
		s.logger.Error("Failed to start runner, will retry", slog.Any("error", err))
		return false
	}
	s.startInFlight.Store(true)
	s.startWG.Add(1)
	go func() {
		defer s.startWG.Done()
		_, err := s.provision(s.workCtx, start)
		if err != nil && s.workCtx.Err() == nil && !s.draining.Load() {
			s.logger.Error("Failed to start runner, will retry",
				slog.Any("error", err),
			)
		}
		s.startInFlight.Store(false)
		s.signalReconcile()
	}()
	return true
}

// DesiredRunnerCount reports the live target, including idle-window expiry
// between listener messages.
func (s *ScaleSetController) DesiredRunnerCount() int {
	target, _ := s.scaleTarget()
	return target
}

func (s *ScaleSetController) scaleTarget() (target int, canScale bool) {
	s.desiredMu.Lock()
	defer s.desiredMu.Unlock()
	desired := min(s.desiredRunners, s.maxRunners)
	idle := s.minRunners
	if s.autoMinRunners && (desired > 0 || time.Now().Before(s.warmUntil)) {
		idle = 1
	}
	return desired + min(idle, s.maxRunners-desired), s.pendingCompletions == 0 && !s.demandStale
}

func (s *ScaleSetController) removeClaimedInstance(ctx context.Context, name, instanceID string) {
	removeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	s.collectFailure(removeCtx, name, instanceID)
	keep, err := s.deregister(removeCtx, name, instanceID)
	if keep {
		cancel()
		s.signalReconcile()
		return
	}
	if err == nil {
		err = s.provider.RemoveInstance(removeCtx, instanceID)
	}
	cancel()
	if err == nil {
		s.finishRemoval(name, instanceID)
		return
	}

	delay, tracked := s.instances.retryRemoval(name, instanceID, time.Now())
	if !tracked || ctx.Err() != nil {
		return
	}
	s.logger.Error("Failed to remove runner, will retry",
		slog.String("name", name),
		slog.Duration("retryIn", delay),
		slog.Any("error", err),
	)
	if !s.draining.Load() {
		time.AfterFunc(delay, s.signalReconcile)
	}
}

// deregister removes a runner that looks idle from GitHub before its instance
// is destroyed. GitHub assigns a job to a runner before the listener delivers
// JobStarted, sometimes minutes before, so local state can call a runner idle
// while it already holds a job. GitHub refuses to remove a runner with a job,
// which makes it the only reliable judge. keep reports that the runner holds a
// job and was restored to busy, so the caller must not destroy it.
func (s *ScaleSetController) deregister(ctx context.Context, name, instanceID string) (keep bool, err error) {
	runnerID, needed := s.instances.deregistration(name, instanceID)
	if !needed {
		return false, nil
	}
	if runnerID == 0 {
		// Current readiness failures can still hold jobs, even without the JIT
		// runner ID. Preserve them until work evidence or explicit shutdown.
		return false, errors.New("cannot safely deregister runner with unknown ID")
	}
	err = s.scalesetClient.RemoveRunner(ctx, int64(runnerID))
	switch {
	case err == nil, errors.Is(err, scaleset.RunnerNotFoundError):
		return false, nil
	case errors.Is(err, scaleset.JobStillRunningError):
		if !s.instances.restoreBusy(name, instanceID) {
			return false, nil // the job completed meanwhile
		}
		s.recordWorkSuccessFor(s.instances.attempt(name))
		s.logger.Info("Runner holds a job GitHub assigned before JobStarted arrived; keeping it",
			slog.String("name", name))
		return true, nil
	default:
		return false, fmt.Errorf("deregister runner %s: %w", name, err)
	}
}

func (s *ScaleSetController) signalReconcile() {
	if s.draining.Load() {
		return
	}
	s.acquireMu.Lock()
	defer s.acquireMu.Unlock()
	if s.cancelAcquire != nil {
		s.cancelAcquire()
	}
	// Cancel the old wait before publishing the wakeup. Otherwise the worker
	// can consume this signal, start a new wait, and have that wait cancelled
	// by its own signal with no wakeup left to resume reconciliation.
	select {
	case s.reconcile <- struct{}{}:
	default:
	}
}

// acquireCapacity waits for a host capacity lease but gives up as soon as the
// reconciler is signalled. The signalled work is often a cleanup, and only the
// reconciler claims cleanups — including the one that would release the lease
// this wait is for — so waiting through a signal can deadlock the scale set.
func (s *ScaleSetController) acquireCapacity() (*capacity.Lease, error) {
	ctx, cancel := context.WithCancel(s.workCtx)
	defer cancel()
	s.acquireMu.Lock()
	s.cancelAcquire = cancel
	// A signal sent before cancelAcquire was set is still in the channel.
	signalled := len(s.reconcile) > 0
	s.acquireMu.Unlock()
	defer func() {
		s.acquireMu.Lock()
		s.cancelAcquire = nil
		s.acquireMu.Unlock()
	}()
	if signalled {
		return nil, context.Canceled
	}
	s.setCapacityWaiting(true)
	defer s.setCapacityWaiting(false)
	return s.capacity.Acquire(ctx)
}

// pendingStart is a runner whose name and lease are reserved in the instance
// state and whose provisioning has not begun.
type pendingStart struct {
	name    string
	lease   *capacity.Lease
	started time.Time
	attempt startAttempt
}

// reserveStart names a new runner and records it as provisioning, so it
// counts toward the scale target and holds its lease before any I/O begins.
// It takes over the lease and releases it on failure.
func (s *ScaleSetController) reserveStart(lease *capacity.Lease) (pendingStart, error) {
	start := pendingStart{name: provider.NewRunnerName(), lease: lease, started: time.Now()}
	if !s.instances.reserve(start.name, lease) {
		lease.Release()
		return pendingStart{}, fmt.Errorf("runner name collision: %s", start.name)
	}
	start.attempt = s.recordStartAttempt(start.started)
	s.instances.setAttempt(start.name, start.attempt)
	return start, nil
}

// provision registers the reserved runner with GitHub and starts its
// instance. It may block for as long as the provider takes.
func (s *ScaleSetController) provision(ctx context.Context, start pendingStart) (string, error) {
	name, lease, started, attempt := start.name, start.lease, start.started, start.attempt
	jitRunnerID := 0
	requestedJIT := false
	fail := func(reason string, err error) (string, error) {
		s.recordStartFailureFor(ctx, reason, attempt)
		if jitRunnerID > 0 {
			s.queueRegistration(name, jitRunnerID)
		}
		s.instances.failProvision(name)
		lease.Release()
		if jitRunnerID > 0 {
			s.signalReconcile()
		}
		// Provisioning has ended; known registrations remain owned by the
		// direct cleanup queue, while a sweep may discover unknown IDs.
		if requestedJIT && s.startFailed != nil {
			s.startFailed()
		}
		return "", err
	}

	// Cheap statfs before committing to a job: a runner that fills the disk
	// mid-build can take the whole host down. Reclaim failures are logged,
	// never fatal — refusing to serve jobs is worse than a full disk warning.
	if s.diskChecker != nil {
		if need, err := s.diskChecker.NeedsReclaim(); err != nil {
			s.logger.Warn("Disk check failed, starting runner anyway", slog.Any("error", err))
		} else if need {
			s.logger.Info("Free space below threshold, reclaiming before starting runner")
			s.reclaimBeforeStart(ctx)
		}
	}

	if preflight, ok := s.provider.(provider.InstancePreflight); ok {
		if err := preflight.CheckStart(ctx); err != nil {
			return fail("provider_preflight_failed", err)
		}
	}

	requestedJIT = true
	jit, err := s.scalesetClient.GenerateJitRunnerConfig(
		ctx,
		&scaleset.RunnerScaleSetJitRunnerSetting{
			Name: name,
		},
		s.scaleSetID,
	)
	if err != nil {
		return fail("jit_config_failed", fmt.Errorf("failed to generate JIT config: %w", err))
	}

	if jit.Runner != nil {
		jitRunnerID = jit.Runner.ID
	}
	s.instances.setJIT(name, jit.EncodedJITConfig, jitRunnerID)
	instanceID, err := s.provider.StartInstance(ctx, name, jit.EncodedJITConfig)
	if err != nil {
		return fail("provider_start_failed", err)
	}

	runnerID := jitRunnerID
	ready, needsReadiness := s.provider.(provider.InstanceReadiness)
	readyCtx, cancelReady := context.WithCancel(s.workCtx)
	var removeNow, tracked bool
	if needsReadiness {
		removeNow, tracked = s.instances.markProvisioned(name, instanceID, runnerID, cancelReady)
	} else {
		cancelReady()
		removeNow, tracked = s.instances.markReady(name, instanceID, runnerID)
	}
	if !tracked {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		_ = s.provider.RemoveInstance(cleanCtx, instanceID)
		cancel()
		lease.Release()
		return "", fmt.Errorf("runner %s was no longer tracked after provider start", name)
	}
	if !needsReadiness {
		s.recordStartSuccessFor(attempt)
	}
	s.logger.Info("Runner started",
		slog.String("name", name),
		slog.String("instanceID", instanceID),
		slog.Duration("startupTime", time.Since(started)),
	)
	if removeNow && !s.draining.Load() {
		cancelReady()
		// The background worker will observe the removing phase on its next
		// reconcile pass and perform provider cleanup.
		s.signalReconcile()
		return name, nil
	}
	if s.draining.Load() {
		cancelReady()
		if !removeNow {
			if _, _, mine := s.instances.markDone(name, reasonDrain, ""); !mine {
				// The runner was published as idle above, and a removal claimed
				// it before the drain began. That removal asks GitHub about the
				// runner, and the drain retries it. A second cleanup here could
				// find the runner already restored to busy, see nothing left to
				// ask, and destroy it.
				return name, nil
			}
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		keep, err := s.deregister(cleanCtx, name, instanceID)
		if keep {
			cancel()
			return name, nil // Drain waits for its job like any busy runner
		}
		if err == nil {
			err = s.provider.RemoveInstance(cleanCtx, instanceID)
		}
		cancel()
		if err != nil {
			return "", fmt.Errorf("remove runner started during shutdown: %w", err)
		}
		s.finishRemoval(name, instanceID)
		return name, nil
	}
	if watcher, ok := s.provider.(provider.InstanceWatcher); ok {
		s.observerWG.Add(1)
		go func() { defer s.observerWG.Done(); s.watchInstance(s.workCtx, watcher, name, instanceID) }()
	}
	if needsReadiness {
		s.observerWG.Add(1)
		go func() { defer cancelReady(); s.waitReady(readyCtx, ready, name, instanceID, attempt) }()
	}
	return name, nil
}

// preJobReclaimTimeout bounds the synchronous reclaim that
// provision performs when free space is low. This is how long a
// job start may be delayed, so it is chosen against both edges rather than
// picked for roundness:
//
//   - It must comfortably exceed the cheapest, highest-value tier's real
//     cost, or the reclaim would time out before doing the one thing it is
//     best at. Pruning a large dangling-image backlog has taken about a
//     minute on a real host, so anything at or under that would routinely
//     be cut off mid-Tier1.
//   - It must stay small next to a reconcile burst that may perform the check
//     once per new runner. Reconciliation is off the listener path, but an
//     excessive bound would still delay usable capacity for queued jobs.
//
// Nothing is lost when the deadline cuts a sweep short: the guard's own
// periodic ticker and the four store sweepers reclaim the remainder on
// their normal schedules. The job starts either way — the spec's
// error-handling table is explicit that a reclaim timeout warns and
// proceeds, never refuses service.
const preJobReclaimTimeout = 2 * time.Minute

// reclaimBeforeStart runs the disk guard's sweep under preJobReclaimTimeout.
// The individual stores carry their own 10-minute bounds, but nothing bounds
// the aggregate: a sweep walks every store on every filesystem, so without
// this the sum of those bounds is what a job start could wait for.
func (s *ScaleSetController) reclaimBeforeStart(ctx context.Context) {
	s.reclaimBeforeStartWith(ctx, preJobReclaimTimeout)
}

// reclaimBeforeStartWith is the testable core: it sweeps under the supplied
// timeout, so a test can drive the deadline path without waiting out
// preJobReclaimTimeout for real.
func (s *ScaleSetController) reclaimBeforeStartWith(ctx context.Context, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := s.diskChecker.Sweep(ctx); err != nil {
		s.logger.Warn("Reclaim before runner start failed", slog.Any("error", err))
	}
	// Only the deadline is worth reporting: a cancelled parent means the
	// process is shutting down, which is not a reclaim problem.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		s.logger.Warn("Reclaim before runner start timed out, starting runner anyway",
			slog.Duration("timeout", timeout))
	}
}

func (s *ScaleSetController) watchInstance(ctx context.Context, watcher provider.InstanceWatcher, name, instanceID string) {
	for {
		err := watcher.WaitInstance(ctx, instanceID)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, provider.ErrRunnerGone) {
			// The instance still runs, so it stays watched: GitHub may say
			// its runner holds a job, and it is asked again on the next report.
			if !s.instances.tracked(name, instanceID) {
				return
			}
			s.handleRunnerGone(name, instanceID)
			continue
		}
		if !s.instances.contains(name, instanceID) {
			return
		}
		if err == nil {
			break
		}
		s.logger.Warn("Runner monitor failed; retrying", slog.String("name", name), slog.Any("error", err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	s.handleExit(ctx, name, instanceID)
}

// handleRunnerGone removes an instance whose runner process is gone while the
// instance itself still runs. The check can be wrong and a job can outlive
// the process that took it, so the runner is removed as one that looks idle:
// GitHub is asked first, and a runner it says holds a job stays.
func (s *ScaleSetController) handleRunnerGone(name, instanceID string) {
	attempt, worked, marked := s.instances.markRunnerGone(name, instanceID)
	if !marked {
		return // already being removed
	}
	if !worked {
		s.recordStartFailureFor(s.workCtx, "runner_exited_before_ready", attempt)
	}
	s.logger.Warn("Runner process is gone while its instance still runs; asking GitHub before removing it", slog.String("name", name))
	s.signalReconcile()
}

func (s *ScaleSetController) handleExit(ctx context.Context, name, instanceID string) {
	s.desiredMu.Lock()
	crashRevision := s.desiredRevision
	s.desiredMu.Unlock()
	attempt, unassigned, worked, removed := s.instances.markExited(name, instanceID)
	if !removed {
		return // normal JobCompleted path already removed it from state
	}
	s.desiredMu.Lock()
	// Do not overwrite a desired callback that arrived after the crash was
	// observed. Otherwise establish the barrier before releasing capacity, so
	// a controller waiting in Acquire cannot wake and scale from stale demand.
	if s.desiredRevision == crashRevision {
		s.demandStale = true
	}
	s.desiredMu.Unlock()
	if unassigned {
		s.recordStartFailureFor(s.workCtx, "runner_exited_before_ready", attempt)
	} else if worked {
		s.runtimeMu.Lock()
		s.runtime.UnexpectedExits++
		s.runtimeMu.Unlock()
	}
	s.logger.Warn("Runner exited before job completion; scheduling cleanup", slog.String("name", name))

	// Wake cleanup/accounting, but wait for a fresh desired-count callback
	// before replacing the runner. The previous desired value may still include
	// the job that was running on this now-dead runner.
	s.signalReconcile()
}

// Drain stops taking new work and waits for in-flight jobs and runner cleanup.
// Apparently idle runners are deregistered before their instances are removed,
// so GitHub can retain runners it assigned before JobStarted arrived. Failed
// cleanup is retried until it succeeds or ctx expires.
//
// The listener must remain running while this method waits: JobCompleted
// messages delivered through the listener are what move busy runners to zero.
// The caller should cancel the listener only after Drain returns, then invoke
// Shutdown to force-remove anything left after a deadline or removal failure.
func (s *ScaleSetController) Drain(ctx context.Context) error {
	s.draining.Store(true)
	s.stopWork()
	started := time.Now()

	// Let cancellation unwind a capacity wait or provider start before taking
	// the idle snapshot. The state transition to removing is atomic with
	// HandleJobStarted's idle→busy transition, preserving the drain boundary.
	if err := s.waitWorker(ctx); err != nil {
		return err
	}
	s.instances.idleForRemoval()

	_, busy := s.instances.counts()
	s.logger.Info("Draining runners", slog.Int("busy", busy), slog.Int("pendingRegistrations", s.registrationCount()))

	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	progress := time.NewTicker(30 * time.Second)
	defer progress.Stop()

	for {
		// Reconciliation has stopped, so drain owns cleanup, including retries
		// left by a scale-down or startup cancelled by stopWork.
		for ctx.Err() == nil {
			name, instanceID, ok := s.instances.claimRemoval(time.Now())
			if !ok {
				break
			}
			s.removeClaimedInstance(ctx, name, instanceID)
		}
		_, _, busy, removing := s.instances.lifecycleCounts()
		if busy == 0 && removing == 0 {
			// Registration-only failures cannot keep jobs alive locally. Leave
			// them for Shutdown's bounded final pass and optional crash recovery.
			s.logger.Info("Runner drain complete", slog.Duration("waited", time.Since(started)), slog.Int("pendingRegistrations", s.registrationCount()))
			return nil
		}

		select {
		case <-ctx.Done():
			s.logger.Warn("Runner drain ended before all jobs completed",
				slog.Int("pendingRegistrations", s.registrationCount()),
				slog.Int("busy", busy),
				slog.Int("removing", removing),
				slog.Duration("waited", time.Since(started)),
				slog.Any("error", ctx.Err()))
			return ctx.Err()
		case <-poll.C:
		case <-progress.C:
			s.logger.Info("Waiting for runner drain",
				slog.Int("pendingRegistrations", s.registrationCount()),
				slog.Int("busy", busy),
				slog.Int("removing", removing),
				slog.Duration("waited", time.Since(started)))
		}
	}
}

// Shutdown force-removes all managed runners in parallel.
// The provided context should already be detached from cancellation
// (e.g. via context.WithoutCancel); this method adds a timeout to
// prevent hanging if a provider operation is unresponsive.
func (s *ScaleSetController) Shutdown(ctx context.Context) {
	s.logger.Info("Shutting down runners")
	s.draining.Store(true)
	s.stopWork()

	shutdownCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_ = s.waitWorker(shutdownCtx)

	var wg sync.WaitGroup
	removeRunner := func(name string, instance managedInstance) {
		if instance.id == "" {
			instance.lease.Release()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer instance.lease.Release()
			s.logger.Debug("Removing runner", slog.String("name", name))
			if err := s.provider.RemoveInstance(shutdownCtx, instance.id); err != nil {
				s.logger.Error("Failed to remove runner", slog.String("name", name), slog.Any("error", err))
				return
			}
			s.logRemoved(name, instance.id, reasonShutdown, instance.job)
		}()
	}

	for name, instance := range s.instances.detachAll() {
		removeRunner(name, instance)
	}

	wg.Wait()
	s.flushRegistrations(shutdownCtx)
	s.provider.Shutdown(shutdownCtx)
}

func (s *ScaleSetController) stopWork() {
	s.stopOnce.Do(func() {
		s.cancelWork()
		s.desiredMu.Lock()
		if s.warmTimer != nil {
			s.warmTimer.Stop()
		}
		s.desiredMu.Unlock()
		s.runtimeMu.Lock()
		s.clearRetryLocked()
		s.runtimeMu.Unlock()
	})
}

func (s *ScaleSetController) waitWorker(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.workerWG.Wait()
		// Once the worker has stopped, no new cleanup or start goroutines can
		// be added. A start adds observers, so it is waited for before them.
		s.cleanupWG.Wait()
		s.startWG.Wait()
		s.observerWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *ScaleSetController) finishRemoval(name, instanceID string) {
	removed, ok := s.instances.finishRemoval(name, instanceID)
	if !ok {
		return
	}
	removed.lease.Release()
	s.logRemoved(name, instanceID, removed.reason, removed.job)
	s.signalReconcile()
}

// logRemoved is the one "Runner removed" line every departure emits. It names
// the job the runner served when it had one, so an operator can tie the
// instance back to a workflow run without cross-referencing debug output.
func (s *ScaleSetController) logRemoved(name, instanceID, reason string, job jobRef) {
	attrs := []any{
		slog.String("name", name),
		slog.String("instanceID", instanceID),
		slog.String("reason", reason),
	}
	if job.id != "" {
		attrs = append(attrs,
			slog.String("jobId", job.id),
			slog.String("repo", job.repo),
			slog.Int64("workflowRunId", job.runID),
			slog.String("job", job.name),
		)
		if job.result != "" {
			attrs = append(attrs, slog.String("result", job.result))
		}
	}
	s.logger.Info("Runner removed", attrs...)
}

// jobRefFrom keeps the fields of a scale set job message that identify the
// job to a human: which repository and run it belongs to and what it is called.
func jobRefFrom(m *scaleset.JobMessageBase) jobRef {
	repo := m.RepositoryName
	if m.OwnerName != "" {
		repo = m.OwnerName + "/" + repo
	}
	return jobRef{id: m.JobID, name: m.JobDisplayName, repo: repo, runID: m.WorkflowRunID}
}

// HasRunner reports whether the controller tracks a runner of this name in
// any phase, including pending registration-only cleanup. Both state stores
// are read under their locks. reserveStart reserves a name before
// it asks GitHub for the JIT registration, so each new registration is local
// before it exists on GitHub.
func (s *ScaleSetController) HasRunner(name string) bool {
	return s.instances.hasName(name) || s.hasPendingRegistration(name)
}

// InstanceCounts returns the number of idle and busy runners.
func (s *ScaleSetController) InstanceCounts() (idle, busy int) {
	return s.instances.counts()
}

// InstanceLifecycleCounts exposes the complete controller state machine for
// health reporting without changing the older idle/busy counter contract.
func (s *ScaleSetController) InstanceLifecycleCounts() (provisioning, idle, busy, removing int) {
	return s.instances.lifecycleCounts()
}
