package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"testing"
	"time"
)

const deleteFailedMessage = "Failed to delete VM; it stays on disk until orphan cleanup removes it"

// A VM that could not be deleted stays on disk, and a VM that has run can
// hold many gigabytes. Each case below is a cleanup whose `tart delete`
// fails. The provider goes on, but the operator has to be told.
func TestTartProvider_FailedDeleteIsLogged(t *testing.T) {
	deleteFails := cmdResult{err: errors.New("exit status 1: Error: The file couldn't be removed")}
	for _, tc := range []struct {
		name    string
		results map[string]cmdResult
	}{
		{name: "after a failed clone", results: map[string]cmdResult{
			"tart clone":  {err: errors.New("signal: killed")},
			"tart delete": deleteFails,
		}},
		{name: "after a failed resource setting", results: map[string]cmdResult{
			"tart set":    {err: errors.New("exit status 1")},
			"tart delete": deleteFails,
		}},
		{name: "after a start that failed on a stopped VM", results: map[string]cmdResult{
			"tart exec runner-abc test": {err: errors.New("exit status 1")},
			"tart delete":               deleteFails,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &recordingHandler{}
			p, _ := newLiveVMProvider(tc.results)
			p.logger = slog.New(logs)
			p.cpu = 4

			if _, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config"); err == nil {
				t.Fatal("test setup: StartInstance() succeeded")
			}
			if n := logs.count(slog.LevelWarn, deleteFailedMessage); n != 1 {
				t.Fatalf("failed delete logged %d times, want 1", n)
			}
		})
	}
}

// A clone that failed before Tart created anything leaves nothing to delete.
// That is the usual case, and it must not log a failure.
func TestTartProvider_DeletingVMThatIsNotThereIsNotLogged(t *testing.T) {
	logs := &recordingHandler{}
	p, _ := newLiveVMProvider(map[string]cmdResult{
		"tart clone":  {err: errors.New("signal: killed")},
		"tart delete": {err: errors.New(`exit status 2: the specified VM "runner-abc" does not exist`)},
	})
	p.logger = slog.New(logs)

	if _, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config"); err == nil {
		t.Fatal("test setup: StartInstance() succeeded")
	}
	if n := logs.count(slog.LevelWarn, deleteFailedMessage); n != 0 {
		t.Fatalf("logged %d failed deletes for a VM that was never there", n)
	}
}

// tartMissing is the failure of a `tart` that cannot be run at all, wrapped
// the way the command runner wraps it. Its text says "not found", like the
// error of a VM that does not exist.
func tartMissing(args string) error {
	return fmt.Errorf("tart %s: %w: ", args, &exec.Error{Name: "tart", Err: exec.ErrNotFound})
}

// A VM that is gone can be treated as deleted. A `tart` that could not be run
// says nothing about the VM: after a failed start it may still be running,
// so its host slot must stay held, and the failed delete must be reported.
func TestTartProvider_TartThatCannotRunIsNotAVMThatIsGone(t *testing.T) {
	logs := &recordingHandler{}
	p, live := newLiveVMProvider(map[string]cmdResult{
		"tart exec runner-abc test": {err: errors.New("exit status 1")},
		"tart stop":                 {err: tartMissing("stop runner-abc")},
		"tart delete":               {err: tartMissing("delete runner-abc")},
	})
	live.exitDelay = time.Second // the VM is still going when cleanup decides
	p.logger = slog.New(logs)
	t.Cleanup(func() { p.Shutdown(context.Background()) })

	if _, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config"); err == nil {
		t.Fatal("test setup: StartInstance() succeeded")
	}
	if hostSlotsAllFree(p) {
		t.Fatal("host slot returned although nothing showed the VM had stopped")
	}
	if n := logs.count(slog.LevelWarn, deleteFailedMessage); n != 1 {
		t.Fatalf("failed delete logged %d times, want 1", n)
	}
	if tartInstanceAbsent(tartMissing("delete runner-abc")) {
		t.Fatal("a tart that cannot run was taken for a VM that does not exist")
	}
}
