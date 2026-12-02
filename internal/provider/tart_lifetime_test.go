package provider

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// liveVMRunner keeps `tart run` blocked until its context ends, as the real
// command does for as long as the VM is up. Every other command answers from
// the embedded mock.
type liveVMRunner struct {
	*mockCommandRunner
	running   atomic.Int32                          // `tart run` commands that have not returned
	exitDelay time.Duration                         // how long a killed `tart run` takes to return
	runCtx    typedSyncMap[string, context.Context] // the context each VM's `tart run` was given
}

func (r *liveVMRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "tart" || len(args) < 2 || args[0] != "run" {
		return r.mockCommandRunner.Run(ctx, name, args...)
	}
	r.running.Add(1)
	defer r.running.Add(-1)
	r.runCtx.Store(args[1], ctx)
	_, _ = r.mockCommandRunner.Run(ctx, name, args...) // record the call
	<-ctx.Done()
	time.Sleep(r.exitDelay)
	return nil, ctx.Err()
}

func (r *liveVMRunner) RunStreaming(ctx context.Context, name string, args ...string) error {
	_, err := r.Run(ctx, name, args...)
	return err
}

// killed reports whether the VM's `tart run` has been told to stop. Unlike
// watching for the command to return, the answer does not depend on when its
// goroutine is scheduled.
func (r *liveVMRunner) killed(t *testing.T, vmName string) bool {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		if ctx, ok := r.runCtx.Load(vmName); ok {
			return ctx.Err() != nil
		}
		if time.Now().After(deadline) {
			t.Fatalf("`tart run %s` never started", vmName)
		}
		time.Sleep(time.Millisecond)
	}
}

func newLiveVMProvider(results map[string]cmdResult) (*TartProvider, *liveVMRunner) {
	cmd := &liveVMRunner{mockCommandRunner: &mockCommandRunner{results: results}}
	p := newTestTartProvider(cmd.mockCommandRunner)
	p.cmd = cmd
	return p, cmd
}

func startLiveVM(t *testing.T, p *TartProvider) (string, *runnerVM) {
	t.Helper()
	instanceID, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() error: %v", err)
	}
	vm, ok := p.activeVMs.Load(instanceID)
	if !ok {
		t.Fatal("started VM is not tracked")
	}
	return instanceID, vm
}

func waitVMExit(t *testing.T, vm *runnerVM, what string) {
	t.Helper()
	select {
	case <-vm.done:
	case <-time.After(time.Second):
		t.Fatalf("VM still running after %s", what)
	}
}

func hostSlotsAllFree(p *TartProvider) bool {
	permits := p.coordinator.macOSPermits
	return len(permits) == cap(permits)
}

// shutdownWithin fails the test if Shutdown is still running after limit.
func shutdownWithin(t *testing.T, p *TartProvider, ctx context.Context, limit time.Duration) {
	t.Helper()
	returned := make(chan struct{})
	go func() { defer close(returned); p.Shutdown(ctx) }()
	select {
	case <-returned:
	case <-time.After(limit):
		t.Fatalf("Shutdown still running after %s", limit)
	}
}

// A drain cancels the context the controller started the instance with while
// the VM may be running a job. Only removal may end the VM.
func TestTartProvider_VMOutlivesStartContextUntilRemoved(t *testing.T) {
	p, live := newLiveVMProvider(nil)
	startCtx, endStart := context.WithCancel(context.Background())
	defer endStart()

	instanceID, err := p.StartInstance(startCtx, "runner-abc", "mock-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() error: %v", err)
	}
	vm, ok := p.activeVMs.Load(instanceID)
	if !ok {
		t.Fatal("started VM is not tracked")
	}

	endStart()
	if live.killed(t, instanceID) {
		t.Fatal("VM ended when the start context was cancelled")
	}

	if err := p.RemoveInstance(context.Background(), instanceID); err != nil {
		t.Fatalf("RemoveInstance() error: %v", err)
	}
	waitVMExit(t, vm, "RemoveInstance")
}

// A VM whose removal failed is no longer stopped by its start context, so
// Shutdown is the last chance to end it. Shutdown returning lets the process
// exit, and a `tart run` that is still being killed then would outlive it.
func TestTartProvider_ShutdownWaitsForVMWhoseRemovalFailed(t *testing.T) {
	p, live := newLiveVMProvider(map[string]cmdResult{
		"tart stop":   {err: errors.New("stop failed")},
		"tart delete": {err: errors.New("delete failed")},
	})
	live.exitDelay = 20 * time.Millisecond
	instanceID, vm := startLiveVM(t, p)
	if err := p.RemoveInstance(context.Background(), instanceID); err == nil {
		t.Fatal("cleanup failure was hidden")
	}
	if live.killed(t, instanceID) {
		t.Fatal("test setup: the failed removal already ended the VM")
	}

	p.Shutdown(context.Background())

	if !vmExited(vm) {
		t.Fatal("Shutdown returned while the VM's process was still running")
	}
	if !hostSlotsAllFree(p) {
		t.Fatal("host slot not returned after Shutdown ended the VM")
	}
}

// Nothing else returns the slot of a VM that was never removed, and other
// scale sets on the host share those slots.
func TestTartProvider_ShutdownReturnsSlotOfVMNeverRemoved(t *testing.T) {
	p, _ := newLiveVMProvider(nil)
	_, vm := startLiveVM(t, p)

	p.Shutdown(context.Background())

	if !vmExited(vm) {
		t.Fatal("Shutdown returned while the VM's process was still running")
	}
	if !hostSlotsAllFree(p) {
		t.Fatal("host slot still held after Shutdown")
	}
}

// gatedBootRunner holds a booting VM at its guest-agent check, bootVM's last
// step, for as long as hold blocks. The check then succeeds whatever became
// of its context, as a `tart exec` that had already answered would.
type gatedBootRunner struct {
	*liveVMRunner
	atGate chan struct{} // signalled when a boot reaches the check
	hold   func(ctx context.Context)
}

func (r *gatedBootRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "tart" && len(args) == 3 && args[0] == "exec" && args[2] == "true" {
		select {
		case r.atGate <- struct{}{}:
		default:
		}
		r.hold(ctx)
		return nil, nil
	}
	return r.liveVMRunner.Run(ctx, name, args...)
}

func newGatedBootProvider(hold func(ctx context.Context)) (*TartProvider, *gatedBootRunner) {
	p, live := newLiveVMProvider(nil)
	cmd := &gatedBootRunner{liveVMRunner: live, atGate: make(chan struct{}, 1), hold: hold}
	p.cmd = cmd
	return p, cmd
}

func (r *gatedBootRunner) waitAtGate(t *testing.T) {
	t.Helper()
	select {
	case <-r.atGate:
	case <-time.After(time.Second):
		t.Fatal("no VM reached its guest-agent check")
	}
}

// A start that is still booting its VM holds the only handle to it. Shutdown
// cannot wait for that start, so it has to end the VM without the handle.
func TestTartProvider_ShutdownEndsVMOfStartStillInFlight(t *testing.T) {
	release := make(chan struct{})
	p, cmd := newGatedBootProvider(func(context.Context) { <-release })
	startReturned := make(chan struct{})
	go func() {
		defer close(startReturned)
		_, _ = p.StartInstance(context.Background(), "runner-abc", "mock-jit-config")
	}()
	cmd.waitAtGate(t)

	shutdownWithin(t, p, context.Background(), time.Second)
	if n := cmd.running.Load(); n != 0 {
		t.Fatalf("%d VM(s) still running after Shutdown", n)
	}

	close(release)
	select {
	case <-startReturned:
	case <-time.After(time.Second):
		t.Fatal("StartInstance did not return")
	}
}

// deadlineRunner counts the `tart delete` commands that could run forever.
type deadlineRunner struct {
	*mockCommandRunner
	unboundedDeletes atomic.Int32
}

func (r *deadlineRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if _, bounded := ctx.Deadline(); !bounded && name == "tart" && len(args) > 0 && args[0] == "delete" {
		r.unboundedDeletes.Add(1)
	}
	return r.mockCommandRunner.Run(ctx, name, args...)
}

// A start runs this cleanup while a drain waits for the start.
func TestTartProvider_CloneCleanupAfterFailedConfigureIsBounded(t *testing.T) {
	cmd := &deadlineRunner{mockCommandRunner: &mockCommandRunner{results: map[string]cmdResult{
		"tart set": {err: errors.New("set failed")},
	}}}
	p := newTestTartProvider(cmd.mockCommandRunner)
	p.cmd = cmd
	p.cpu = 2

	if _, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config"); err == nil {
		t.Fatal("StartInstance() succeeded although `tart set` failed")
	}
	if n := cmd.callCount("tart delete runner-abc"); n != 1 {
		t.Fatalf("clone deleted %d times, want 1", n)
	}
	if n := cmd.unboundedDeletes.Load(); n != 0 {
		t.Fatalf("%d `tart delete` ran without a deadline", n)
	}
}

// readyLineRunner reports when a start looks for the runner's ready line.
type readyLineRunner struct {
	*liveVMRunner
	found bool          // whether the line is there
	asked chan struct{} // signalled on each look
}

func (r *readyLineRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "tart" && len(args) > 2 && args[0] == "exec" && args[2] == "grep" {
		select {
		case r.asked <- struct{}{}:
		default:
		}
		if !r.found {
			return nil, errors.New("exit status 1")
		}
		return nil, nil
	}
	return r.liveVMRunner.Run(ctx, name, args...)
}

func newReadyLineProvider(found bool) (*TartProvider, *readyLineRunner) {
	p, live := newLiveVMProvider(nil)
	cmd := &readyLineRunner{liveVMRunner: live, found: found, asked: make(chan struct{}, 1)}
	p.cmd = cmd
	return p, cmd
}

// A runner is online once it prints its ready line, and GitHub may hand it a
// job before the start has finished checking on it. A drain cancels that
// start. The VM must go back to the controller, which asks GitHub whether the
// runner is busy before it removes anything.
func TestTartProvider_StartCancelledOnceRunnerIsStartedKeepsVM(t *testing.T) {
	p, cmd := newReadyLineProvider(true)
	p.runnerSettle = time.Minute // park the start in the check after the ready line
	startCtx, drain := context.WithCancel(context.Background())
	defer drain()
	go func() { <-cmd.asked; drain() }()

	instanceID, err := p.StartInstance(startCtx, "runner-abc", "mock-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() error although the runner was started: %v", err)
	}
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	if cmd.killed(t, instanceID) {
		t.Fatal("VM ended when the start was cancelled")
	}
	if _, ok := p.activeVMs.Load(instanceID); !ok {
		t.Fatal("VM is not tracked, so nothing can remove it")
	}
	if n := cmd.callCount("tart delete"); n != 0 {
		t.Fatalf("VM deleted %d times", n)
	}
}

// Only a cancelled start hands its VM back. A start that ran out of time has
// a runner that never came online, and that VM is of no use to anyone.
func TestTartProvider_StartPastItsDeadlineStillDestroysVM(t *testing.T) {
	p, cmd := newReadyLineProvider(false)
	p.runnerListenTimeout = time.Minute
	startCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	if _, err := p.StartInstance(startCtx, "runner-abc", "mock-jit-config"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StartInstance() error = %v, want the deadline", err)
	}
	if n := cmd.callCount("tart delete runner-abc"); n != 1 {
		t.Fatalf("VM deleted %d times, want 1", n)
	}
}

// Tart can create the clone and still fail, when the command is killed by a
// cancelled context or a later step of it goes wrong. Nothing tracks that VM
// yet, so the start that asked for it has to delete it.
func TestTartProvider_FailedCloneDeletesWhatItLeft(t *testing.T) {
	cmd := &deadlineRunner{mockCommandRunner: &mockCommandRunner{results: map[string]cmdResult{
		"tart clone": {err: errors.New("signal: killed")},
	}}}
	p := newTestTartProvider(cmd.mockCommandRunner)
	p.cmd = cmd

	if _, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config"); err == nil {
		t.Fatal("StartInstance() succeeded although `tart clone` failed")
	}
	if n := cmd.callCount("tart delete runner-abc"); n != 1 {
		t.Fatalf("clone deleted %d times, want 1", n)
	}
	if n := cmd.unboundedDeletes.Load(); n != 0 {
		t.Fatalf("%d `tart delete` ran without a deadline", n)
	}
	if !hostSlotsAllFree(p) {
		t.Fatal("host slot still held after the failed clone")
	}
}

// A clone that Tart refused because the name is taken created nothing, and
// the VM of that name belongs to someone else.
func TestTartProvider_FailedCloneKeepsVMThatAlreadyExisted(t *testing.T) {
	cmd := &mockCommandRunner{results: map[string]cmdResult{
		"tart clone": {err: errors.New(`exit status 64: Error: VM "runner-abc" already exists, use --overwrite to replace it`)},
	}}
	p := newTestTartProvider(cmd)

	if _, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config"); err == nil {
		t.Fatal("StartInstance() succeeded although `tart clone` failed")
	}
	if n := cmd.callCount("tart delete"); n != 0 {
		t.Fatalf("deleted a VM that already existed (%d `tart delete`)", n)
	}
}

// A clone refused for lack of disk space never reached Tart.
func TestTartProvider_CloneRefusedByFloorDeletesNothing(t *testing.T) {
	cmd := &mockCommandRunner{}
	p := newTestTartProvider(cmd)
	p.cloneFloor = CloneFloor{MinFreeBytes: 1 << 30, FreeBytes: func(string) (uint64, error) { return 0, nil }}

	if _, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config"); !errors.Is(err, ErrBelowCloneFloor) {
		t.Fatalf("StartInstance() error = %v, want the clone floor", err)
	}
	if n := len(cmd.getCalls()); n != 0 {
		t.Fatalf("%d commands ran for a clone that was refused", n)
	}
}

// unreachableAfterReadyRunner answers the checks of a starting runner until
// its ready line has been found, then fails every check on the runner the
// way an unreachable guest does.
type unreachableAfterReadyRunner struct {
	*liveVMRunner
	connected atomic.Bool
}

func (r *unreachableAfterReadyRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "tart" && len(args) > 2 && args[0] == "exec" {
		switch args[2] {
		case "grep":
			r.connected.Store(true)
		case "pgrep":
			if r.connected.Load() {
				return nil, errors.New("tart exec: guest agent is not reachable")
			}
		}
	}
	return r.liveVMRunner.Run(ctx, name, args...)
}

// Once a runner has printed its ready line it is online, and GitHub may hand
// it a job at once. A last check that cannot reach the guest says nothing
// about the runner, so it must not destroy a VM that may be running a job.
func TestTartProvider_UnreachableGuestAfterRunnerConnectedKeepsVM(t *testing.T) {
	p, live := newLiveVMProvider(nil)
	p.cmd = &unreachableAfterReadyRunner{liveVMRunner: live}

	instanceID, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() error although the runner had connected: %v", err)
	}
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	if live.killed(t, instanceID) {
		t.Fatal("VM ended although its runner had connected")
	}
	if _, ok := p.activeVMs.Load(instanceID); !ok {
		t.Fatal("VM is not tracked, so nothing can remove it")
	}
	if n := live.callCount("tart delete"); n != 0 {
		t.Fatalf("VM deleted %d times", n)
	}
}

// startCommandRunner holds the command that launches the runner until its
// context ends, as a `tart exec` whose reply is still on its way does.
type startCommandRunner struct {
	*liveVMRunner
	launching chan struct{}
}

func (r *startCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "tart" && len(args) > 4 && args[0] == "exec" && args[2] == "sh" && strings.Contains(args[4], "nohup") {
		close(r.launching)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.liveVMRunner.Run(ctx, name, args...)
}

// The command that launches the runner can have run in the guest while its
// reply has not reached the host. A drain that cancels the start then cannot
// tell whether a runner is up. The VM must go back to the controller, which
// asks GitHub, as it does for a start cancelled a moment later.
func TestTartProvider_StartCancelledWhileRunnerIsBeingLaunchedKeepsVM(t *testing.T) {
	p, live := newLiveVMProvider(nil)
	cmd := &startCommandRunner{liveVMRunner: live, launching: make(chan struct{})}
	p.cmd = cmd
	startCtx, drain := context.WithCancel(context.Background())
	defer drain()
	go func() { <-cmd.launching; drain() }()

	instanceID, err := p.StartInstance(startCtx, "runner-abc", "mock-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() error although the runner may have been launched: %v", err)
	}
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	if live.killed(t, instanceID) {
		t.Fatal("VM ended when the start was cancelled")
	}
	if _, ok := p.activeVMs.Load(instanceID); !ok {
		t.Fatal("VM is not tracked, so nothing can remove it")
	}
}

// While a runner starts, a check that cannot reach the guest says nothing
// about it. The runner may already be connecting, so the start keeps looking
// for the ready line rather than destroying the VM.
func TestTartProvider_UnreachableGuestWhileRunnerStartsDoesNotFailTheStart(t *testing.T) {
	unreachable := cmdResult{err: errors.New("tart exec: guest agent is not reachable")}
	p, live := newLiveVMProvider(nil)
	live.sequences = map[string][]cmdResult{
		"tart exec runner-abc pgrep -f Runner.Listener": {unreachable, unreachable},
	}

	instanceID, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() error: %v", err)
	}
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	if live.killed(t, instanceID) {
		t.Fatal("VM ended although only a check on its runner failed")
	}
}
