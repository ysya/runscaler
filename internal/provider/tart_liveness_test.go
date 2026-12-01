package provider

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A runner process that is not there, as `pgrep` reports it, and a check that
// could not be made at all.
var (
	errRunnerProcessGone = errors.New("exit status 1")
	errGuestUnreachable  = errors.New("exit status 1: Error: unavailable (14): Transport became inactive")
)

// runnerProcessRunner answers the check for the runner process inside a VM.
// Once watched is set, each check takes the next entry of answers; when they
// run out, the last one repeats. A nil answer is a live runner.
type runnerProcessRunner struct {
	*liveVMRunner
	watched atomic.Bool
	checks  atomic.Int32 // checks answered since watched was set

	mu      sync.Mutex
	answers []error
}

func (r *runnerProcessRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if !r.watched.Load() || name != "tart" || len(args) < 3 || args[0] != "exec" || args[2] != "pgrep" {
		return r.liveVMRunner.Run(ctx, name, args...)
	}
	defer r.checks.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	answer := r.answers[0]
	if len(r.answers) > 1 {
		r.answers = r.answers[1:]
	}
	return nil, answer
}

// startWatchedVM starts a VM whose runner then answers checks with answers.
func startWatchedVM(t *testing.T, answers ...error) (*TartProvider, *runnerProcessRunner, string) {
	t.Helper()
	p, live := newLiveVMProvider(nil)
	cmd := &runnerProcessRunner{liveVMRunner: live, answers: answers}
	p.cmd = cmd
	p.runnerWatchPoll = time.Millisecond
	instanceID, _ := startLiveVM(t, p)
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	cmd.watched.Store(true)
	return p, cmd, instanceID
}

// watchUntilChecked runs WaitInstance until the runner has been checked
// enough times to have used up its answers several times over, then cancels
// it and returns what it returned.
func watchUntilChecked(t *testing.T, p *TartProvider, cmd *runnerProcessRunner, instanceID string) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- p.WaitInstance(ctx, instanceID) }()

	deadline := time.Now().Add(2 * time.Second)
	for cmd.checks.Load() < 20 {
		select {
		case err := <-result:
			return err
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("runner checked %d times in 2s, want 20", cmd.checks.Load())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	return <-result
}

// A VM keeps running when the runner inside it dies, so the VM's own exit is
// not enough to watch. An idle runner that died would count as capacity for
// good, and on a host with two VM slots that is half of it.
func TestTartProvider_WaitInstanceReportsRunnerThatDied(t *testing.T) {
	p, cmd, instanceID := startWatchedVM(t, errRunnerProcessGone)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := p.WaitInstance(ctx, instanceID); !errors.Is(err, ErrRunnerGone) {
		t.Fatalf("WaitInstance() = %v, want ErrRunnerGone for a runner that is gone", err)
	}
	if cmd.killed(t, instanceID) {
		t.Fatal("the provider ended the VM itself; removal is the controller's to order")
	}
}

// A VM that stopped can hold no job, and one whose runner is gone still can.
// The caller treats the two differently, so they must not look the same.
func TestTartProvider_WaitInstanceTellsStoppedVMFromGoneRunner(t *testing.T) {
	p, _, instanceID := startWatchedVM(t, nil)
	vm, _ := p.activeVMs.Load(instanceID)

	result := make(chan error, 1)
	go func() { result <- p.WaitInstance(context.Background(), instanceID) }()
	vm.cancel() // the VM stops
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("WaitInstance() = %v, want nil for a VM that stopped", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitInstance() did not return after the VM stopped")
	}
}

// The runner restarts itself to update, and is briefly absent while it does.
// Only checks in a row count: a runner seen alive starts the count again.
func TestTartProvider_WaitInstanceToleratesRunnerRestart(t *testing.T) {
	gone := errRunnerProcessGone
	p, cmd, instanceID := startWatchedVM(t, gone, gone, nil, gone, gone, nil)

	if err := watchUntilChecked(t, p, cmd, instanceID); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitInstance() = %v, want it to keep watching a runner that came back", err)
	}
}

// A check that could not be made says nothing about the runner.
func TestTartProvider_WaitInstanceIgnoresChecksThatFailed(t *testing.T) {
	p, cmd, instanceID := startWatchedVM(t, errGuestUnreachable)

	if err := watchUntilChecked(t, p, cmd, instanceID); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitInstance() = %v, want it to keep watching when the guest cannot be asked", err)
	}
}
