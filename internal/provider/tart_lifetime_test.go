package provider

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// liveVMRunner keeps `tart run` blocked until its context ends, as the real
// command does for as long as the VM is up. Every other command answers from
// the embedded mock.
type liveVMRunner struct {
	*mockCommandRunner
	running atomic.Int32 // `tart run` commands that have not returned
}

func (r *liveVMRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "tart" || len(args) == 0 || args[0] != "run" {
		return r.mockCommandRunner.Run(ctx, name, args...)
	}
	r.running.Add(1)
	defer r.running.Add(-1)
	_, _ = r.mockCommandRunner.Run(ctx, name, args...) // record the call
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r *liveVMRunner) RunStreaming(ctx context.Context, name string, args ...string) error {
	_, err := r.Run(ctx, name, args...)
	return err
}

func newLiveVMProvider(results map[string]cmdResult) (*TartProvider, *liveVMRunner) {
	cmd := &liveVMRunner{mockCommandRunner: &mockCommandRunner{results: results}}
	p := newTestTartProvider(cmd.mockCommandRunner)
	p.cmd = cmd
	return p, cmd
}

// vmStillRunning reports whether the VM's `tart run` is still up after a
// short wait, long enough for a cancelled command to have returned.
func vmStillRunning(p *TartProvider, instanceID string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	return errors.Is(p.WaitInstance(ctx, instanceID), context.DeadlineExceeded)
}

func waitVMExit(t *testing.T, vm *warmVM, what string) {
	t.Helper()
	select {
	case <-vm.done:
	case <-time.After(time.Second):
		t.Fatalf("VM still running after %s", what)
	}
}

// A drain cancels the context the controller started the instance with while
// the VM may be running a job. Only removal may end the VM.
func TestTartProvider_VMOutlivesStartContextUntilRemoved(t *testing.T) {
	p, _ := newLiveVMProvider(nil)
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
	if !vmStillRunning(p, instanceID) {
		t.Fatal("VM ended when the start context was cancelled")
	}

	if err := p.RemoveInstance(context.Background(), instanceID); err != nil {
		t.Fatalf("RemoveInstance() error: %v", err)
	}
	waitVMExit(t, vm, "RemoveInstance")
}

// A VM whose removal failed is no longer stopped by its start context, so
// Shutdown is the last chance to end it before the process exits.
func TestTartProvider_ShutdownEndsVMWhoseRemovalFailed(t *testing.T) {
	p, _ := newLiveVMProvider(map[string]cmdResult{
		"tart stop":   {err: errors.New("stop failed")},
		"tart delete": {err: errors.New("delete failed")},
	})
	instanceID, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() error: %v", err)
	}
	vm, ok := p.activeVMs.Load(instanceID)
	if !ok {
		t.Fatal("started VM is not tracked")
	}
	if err := p.RemoveInstance(context.Background(), instanceID); err == nil {
		t.Fatal("cleanup failure was hidden")
	}
	if !vmStillRunning(p, instanceID) {
		t.Fatal("test setup: the failed removal already ended the VM")
	}

	p.Shutdown(context.Background())
	waitVMExit(t, vm, "Shutdown")

	permits := p.coordinator.macOSPermits
	deadline := time.Now().Add(time.Second)
	for len(permits) != cap(permits) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(permits) != cap(permits) {
		t.Fatal("host slot not returned after Shutdown ended the VM")
	}
}

// gatedBootRunner holds a booting VM at its guest-agent check, bootVM's last
// step, until release is closed. The check ignores its context, as a
// `tart exec` that has already succeeded would.
type gatedBootRunner struct {
	*liveVMRunner
	atGate  chan struct{} // signalled when a boot reaches the check
	release chan struct{}
}

func (r *gatedBootRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "tart" && len(args) == 3 && args[0] == "exec" && args[2] == "true" {
		select {
		case r.atGate <- struct{}{}:
		default:
		}
		<-r.release
		return nil, nil
	}
	return r.liveVMRunner.Run(ctx, name, args...)
}

// A pool worker can finish booting a VM after Shutdown has emptied the pool,
// and may still hand it over instead of destroying it. Which of the two the
// worker does is a coin toss, so the loop makes the handover show up reliably.
func TestTartProvider_ShutdownEndsWarmVMHandedOverLate(t *testing.T) {
	for i := range 40 {
		p, live := newLiveVMProvider(nil)
		cmd := &gatedBootRunner{liveVMRunner: live, atGate: make(chan struct{}, 1), release: make(chan struct{})}
		p.cmd = cmd
		p.poolSize = 1
		p.StartPool(context.Background())

		select {
		case <-cmd.atGate:
		case <-time.After(time.Second):
			t.Fatalf("iteration %d: warm VM never reached its guest-agent check", i)
		}

		shutdownDone := make(chan struct{})
		go func() { defer close(shutdownDone); p.Shutdown(context.Background()) }()
		for p.poolCtx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(time.Millisecond) // let Shutdown find the pool empty first
		close(cmd.release)

		select {
		case <-shutdownDone:
		case <-time.After(time.Second):
			t.Fatalf("iteration %d: Shutdown did not return", i)
		}
		deadline := time.Now().Add(time.Second)
		for live.running.Load() != 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if n := live.running.Load(); n != 0 {
			t.Fatalf("iteration %d: %d warm VM(s) still running after Shutdown", i, n)
		}
		if n := live.callCount("tart delete"); n != 1 {
			t.Fatalf("iteration %d: warm VM deleted %d times, want 1", i, n)
		}
	}
}
