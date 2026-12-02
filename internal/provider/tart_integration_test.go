//go:build unix

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ysya/runscaler/internal/config"
)

// These tests drive the real tart CLI and boot real VMs, so they run only
// where RUNSCALER_TEST_TART_IMAGE names an image prepared by
// scripts/prepare-tart-test-image.sh. See "Tart tests" in docs/development.md.
//
// The image holds a stand-in for the Actions runner, so no test registers
// anything with GitHub.

// defaultTartTestRunnerDir is where the preparation script puts the stand-in
// runner in an image whose account is the `admin` of Cirrus Labs' macOS images.
const defaultTartTestRunnerDir = "/Users/admin/runscaler-test-runner"

// tartStillRunningAfter is how long a test watches a VM that must stay up.
// On a real host, a VM that lost its `tart run` was reported stopped well
// within this.
const tartStillRunningAfter = 5 * time.Second

func tartIntegrationProvider(t *testing.T) *TartProvider {
	t.Helper()
	image := os.Getenv("RUNSCALER_TEST_TART_IMAGE")
	if image == "" {
		t.Skip("set RUNSCALER_TEST_TART_IMAGE to a prepared Tart image to run the Tart integration tests")
	}
	// TestMain points TART_HOME at an empty directory, so the home has to be
	// named here.
	home := os.Getenv("RUNSCALER_TEST_TART_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("resolve the default Tart home: %v", err)
		}
		home = filepath.Join(userHome, ".tart")
	}
	runnerDir := os.Getenv("RUNSCALER_TEST_TART_RUNNER_DIR")
	if runnerDir == "" {
		runnerDir = defaultTartTestRunnerDir
	}

	ss := config.ScaleSetConfig{RunnerImage: image, RegistrationURL: "https://github.com/example", MaxRunners: 2}
	ss.Tart.Home = home
	ss.Tart.RunnerDir = runnerDir
	ss.Tart.MTU = -1 // leave the guest's network alone
	level := slog.LevelWarn
	if testing.Verbose() {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	return NewTartProviderWithCoordinator(ss, logger, NewTartHostCoordinator(config.MaxMacOSVMsPerHost), TartGuestMacOS)
}

// startTartIntegrationVM starts a runner VM and deletes it when the test
// ends, whatever the test did to it.
func startTartIntegrationVM(t *testing.T, p *TartProvider, ctx context.Context) (string, *runnerVM) {
	t.Helper()
	name := NewRunnerName()
	t.Cleanup(func() { forceDeleteTartVM(p, name) })
	began := time.Now()
	instanceID, err := p.StartInstance(ctx, name, "not-a-real-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() after %s: %v", time.Since(began).Round(time.Millisecond), err)
	}
	vm, ok := p.activeVMs.Load(instanceID)
	if !ok {
		t.Fatal("started VM is not tracked")
	}
	t.Logf("%s started in %s", instanceID, time.Since(began).Round(time.Millisecond))
	return instanceID, vm
}

func forceDeleteTartVM(p *TartProvider, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, _ = p.cmd.Run(ctx, "tart", "stop", name)
	_, _ = p.cmd.Run(ctx, "tart", "delete", name)
}

// tartVMState is the VM's state as `tart list` reports it, or "absent".
func tartVMState(t *testing.T, p *TartProvider, name string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	vms, err := ListTartVMs(ctx, p.cmd)
	if err != nil {
		t.Fatalf("tart list: %v", err)
	}
	for _, vm := range vms {
		if vm.Name == name {
			return vm.State
		}
	}
	return "absent"
}

// tartRunProcesses counts the host's `tart run <name>` processes.
func tartRunProcesses(name string) int {
	out, _ := exec.Command("pgrep", "-f", "tart run "+name).Output()
	return len(strings.Fields(string(out)))
}

func requireTartVMRunning(t *testing.T, p *TartProvider, name, when string) {
	t.Helper()
	if state, processes := tartVMState(t, p, name), tartRunProcesses(name); state != "running" || processes == 0 {
		t.Fatalf("%s: VM is not running (state=%s, `tart run` processes=%d)", when, state, processes)
	}
}

func requireHostSlotsFree(t *testing.T, p *TartProvider) {
	t.Helper()
	if !hostSlotsAllFree(p) {
		t.Fatal("a host slot is still held")
	}
}

// A drain cancels the context the controller started the instance with while
// the VM may be running a job. Only removal may end the VM.
func TestTartIntegration_VMOutlivesStartContextUntilRemoved(t *testing.T) {
	p := tartIntegrationProvider(t)
	startCtx, endStart := context.WithCancel(context.Background())
	defer endStart()
	instanceID, _ := startTartIntegrationVM(t, p, startCtx)

	endStart()
	time.Sleep(tartStillRunningAfter)
	requireTartVMRunning(t, p, instanceID, "after the start context was cancelled")

	began := time.Now()
	removeCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := p.RemoveInstance(removeCtx, instanceID); err != nil {
		t.Fatalf("RemoveInstance() error: %v", err)
	}
	t.Logf("RemoveInstance took %s", time.Since(began).Round(time.Millisecond))
	if state := tartVMState(t, p, instanceID); state != "absent" {
		t.Fatalf("VM still listed after RemoveInstance: %s", state)
	}
	requireHostSlotsFree(t, p)
}

// Shutdown returning lets runscaler exit, so the `tart run` of a VM it ends
// must be gone by then, within the time Shutdown allows a killed VM.
func TestTartIntegration_ShutdownWaitsForVMProcessToBeGone(t *testing.T) {
	p := tartIntegrationProvider(t)
	instanceID, vm := startTartIntegrationVM(t, p, context.Background())

	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p.Shutdown(ctx)
	took := time.Since(began)

	t.Logf("Shutdown took %s; VM state is now %s", took.Round(time.Millisecond), tartVMState(t, p, instanceID))
	if processes := tartRunProcesses(instanceID); !vmExited(vm) || processes != 0 {
		t.Fatalf("`tart run` still alive when Shutdown returned (returned=%v, processes=%d)", vmExited(vm), processes)
	}
	if took > vmExitGrace {
		t.Fatalf("Shutdown took %s, longer than the %s it allows a killed VM", took, vmExitGrace)
	}
	requireHostSlotsFree(t, p)
}

// A runner is online once it prints its ready line, and GitHub may hand it a
// job before the start has finished checking on it. A drain that cancels the
// start then must get the VM back, not destroy it.
func TestTartIntegration_StartCancelledOnceRunnerIsStartedKeepsVM(t *testing.T) {
	p := tartIntegrationProvider(t)
	p.runnerSettle = 40 * time.Second // park the start in the check after the ready line
	name := NewRunnerName()
	t.Cleanup(func() { forceDeleteTartVM(p, name) })
	startCtx, drain := context.WithCancel(context.Background())
	defer drain()

	// Cancel the start a moment after the runner has printed its ready line.
	go func() {
		deadline := time.Now().Add(3 * time.Minute)
		for time.Now().Before(deadline) && startCtx.Err() == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, err := p.cmd.Run(ctx, "tart", "exec", name, "grep", "-q", readyMarker, "/tmp/runner.log")
			cancel()
			if err == nil {
				time.Sleep(3 * time.Second) // the start polls every two seconds
				drain()
				return
			}
			time.Sleep(time.Second)
		}
	}()

	began := time.Now()
	instanceID, err := p.StartInstance(startCtx, name, "not-a-real-jit-config")
	took := time.Since(began)
	if err != nil {
		t.Fatalf("StartInstance() after %s: %v", took.Round(time.Millisecond), err)
	}
	if startCtx.Err() == nil {
		t.Fatalf("test setup: the start finished after %s without being cancelled", took.Round(time.Millisecond))
	}
	time.Sleep(tartStillRunningAfter)
	requireTartVMRunning(t, p, instanceID, "after the start was cancelled")

	removeCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := p.RemoveInstance(removeCtx, instanceID); err != nil {
		t.Fatalf("RemoveInstance() error: %v", err)
	}
}

// A VM keeps running when the runner inside it dies. WaitInstance must
// report that runner, and leave the VM for the caller to remove.
func TestTartIntegration_WaitInstanceReportsRunnerThatDied(t *testing.T) {
	p := tartIntegrationProvider(t)
	p.runnerWatchPoll = 2 * time.Second
	instanceID, _ := startTartIntegrationVM(t, p, context.Background())

	// With the runner alive, watching must outlast several checks.
	aliveCtx, stopWatching := context.WithTimeout(context.Background(), 5*runnerGoneAfter*time.Second)
	err := p.WaitInstance(aliveCtx, instanceID)
	stopWatching()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitInstance() = %v while the runner was alive, want it to keep watching", err)
	}

	killCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	_, err = p.cmd.Run(killCtx, "tart", "exec", instanceID, "pkill", "-f", "Runner.Listener")
	cancel()
	if err != nil {
		t.Fatalf("kill the runner inside the VM: %v", err)
	}

	began := time.Now()
	deadCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := p.WaitInstance(deadCtx, instanceID); !errors.Is(err, ErrRunnerGone) {
		t.Fatalf("WaitInstance() = %v after the runner was killed, want ErrRunnerGone", err)
	}
	t.Logf("runner reported gone %s after it was killed", time.Since(began).Round(time.Millisecond))
	requireTartVMRunning(t, p, instanceID, "after the runner was reported gone")

	removeCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := p.RemoveInstance(removeCtx, instanceID); err != nil {
		t.Fatalf("RemoveInstance() error: %v", err)
	}
}

// Guest detection reads the config.json Tart stores for an image, at a path
// worked out from Tart's source. That layout is not a documented interface,
// so this checks it against what a real Tart has stored: every local VM and
// every pulled image it lists must be answered without a clone.
func TestTartIntegration_GuestOfEveryStoredImageIsReadWithoutCloning(t *testing.T) {
	p := tartIntegrationProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	vms, err := ListTartVMs(ctx, p.cmd)
	if err != nil {
		t.Fatalf("tart list: %v", err)
	}
	if len(vms) == 0 {
		t.Fatal("tart lists no image, so nothing was checked")
	}
	for _, vm := range vms {
		guest, ok := tartGuestFromStore(p.home, vm.Name)
		if !ok {
			t.Errorf("%s: stored config not found or not readable, detection would clone", vm.Name)
			continue
		}
		t.Logf("%s: %s", vm.Name, guest)
		// What the store says must be what Tart itself says. `tart get`
		// answers for local VMs only.
		if strings.Contains(vm.Name, "/") {
			continue
		}
		out, err := p.cmd.Run(ctx, "tart", "get", vm.Name, "--format", "json")
		if err != nil {
			t.Errorf("tart get %s: %v", vm.Name, err)
			continue
		}
		var info struct{ OS string }
		if err := json.Unmarshal(out, &info); err != nil {
			t.Errorf("tart get %s: %v", vm.Name, err)
			continue
		}
		if want := map[string]TartGuest{"darwin": TartGuestMacOS, "linux": TartGuestLinux}; want[info.OS] != guest || info.OS == "" {
			t.Errorf("%s: store says %s, tart get says %q", vm.Name, guest, info.OS)
		}
	}
}
