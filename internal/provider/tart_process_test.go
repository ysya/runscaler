//go:build unix

package provider

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// standInTart is a `tart` for tests that need real processes. A VM is a
// directory under $TART_HOME/vms, and it is up for as long as its `tart run`
// process lives. Every `tart exec` succeeds while the VM is up, so a runner
// always looks started and connected.
//
// The other Tart tests answer commands from a mock inside the test process.
// These go through os/exec, as the provider does on a real host: what ends a
// `tart run`, and whether anything waits for it to be gone, depends on how the
// provider handles the process, which a mock cannot show.
const standInTart = `#!/bin/sh
home="${TART_HOME:?TART_HOME is not set}"
cmd="$1"
[ $# -gt 0 ] && shift
dir="$home/vms/$1"

running() {
	pid=$(cat "$dir/pid" 2>/dev/null) && kill -0 "$pid" 2>/dev/null
}

case "$cmd" in
clone)
	dir="$home/vms/$2"
	mkdir -p "$dir" && printf '{"os":"darwin"}' > "$dir/config.json"
	;;
set)
	;;
run)
	[ -d "$dir" ] || { echo "VM \"$1\" does not exist" >&2; exit 1; }
	echo $$ > "$dir/pid"
	exec sleep 86400
	;;
exec)
	tries=0
	until running; do
		tries=$((tries + 1))
		[ "$tries" -gt 40 ] && { echo "VM \"$1\" is not running" >&2; exit 1; }
		sleep 0.05
	done
	;;
stop)
	running || { echo "VM \"$1\" is not running" >&2; exit 2; }
	kill "$pid"
	while kill -0 "$pid" 2>/dev/null; do sleep 0.05; done
	;;
delete)
	[ -d "$dir" ] || { echo "VM \"$1\" does not exist" >&2; exit 1; }
	rm -rf "$dir"
	;;
*)
	echo "stand-in tart: unsupported command $cmd" >&2
	exit 64
	;;
esac
`

// newProcessTartProvider returns a provider that runs standInTart through
// os/exec, with an empty Tart home of its own.
func newProcessTartProvider(t *testing.T) *TartProvider {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tart"), []byte(standInTart), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := newTestTartProvider(nil)
	p.home = t.TempDir()
	p.cmd = TartCommandRunner(p.home)
	// Only `tart` is a stand-in here. With the MTU on auto, the provider
	// would look up the test machine's real route to GitHub.
	p.mtu = -1
	return p
}

// vmProcessAlive reports whether the VM's `tart run` process exists.
func vmProcessAlive(t *testing.T, p *TartProvider, name string) bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(p.home, "vms", name, "pid"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("pid file of %s: %v", name, err)
	}
	return syscall.Kill(pid, 0) == nil
}

func vmDirectories(t *testing.T, p *TartProvider) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(p.home, "vms"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// A drain cancels the context the controller started the instance with while
// the VM may be running a job. The cancelled context must not kill the VM's
// process; removal must.
func TestTartProcess_VMOutlivesStartContextUntilRemoved(t *testing.T) {
	p := newProcessTartProvider(t)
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
	// os/exec kills a cancelled command from another goroutine, so give a
	// kill that should not happen the time to land.
	select {
	case <-vm.done:
		t.Fatal("VM process ended when the start context was cancelled")
	case <-time.After(300 * time.Millisecond):
	}
	if !vmProcessAlive(t, p, instanceID) {
		t.Fatal("VM process is gone although `tart run` has not returned")
	}

	if err := p.RemoveInstance(context.Background(), instanceID); err != nil {
		t.Fatalf("RemoveInstance() error: %v", err)
	}
	waitVMExit(t, vm, "RemoveInstance")
	if got := vmDirectories(t, p); len(got) != 0 {
		t.Fatalf("VMs left after RemoveInstance: %v", got)
	}
}

// Shutdown returning lets runscaler exit. A `tart run` that was told to die
// but has not died yet would outlive it.
func TestTartProcess_ShutdownWaitsForVMProcessToBeGone(t *testing.T) {
	p := newProcessTartProvider(t)
	instanceID, err := p.StartInstance(context.Background(), "runner-abc", "mock-jit-config")
	if err != nil {
		t.Fatalf("StartInstance() error: %v", err)
	}
	if !vmProcessAlive(t, p, instanceID) {
		t.Fatal("test setup: VM process is not running after StartInstance")
	}

	p.Shutdown(context.Background())

	if vmProcessAlive(t, p, instanceID) {
		t.Fatal("VM process still alive when Shutdown returned")
	}
	if !hostSlotsAllFree(p) {
		t.Fatal("host slot still held after Shutdown")
	}
}

// A warm VM belongs to no instance, so only Shutdown can end it and delete
// its clone. The pool worker is already preparing the next VM by then, and
// Shutdown may interrupt that at any step, a `tart clone` included.
func TestTartProcess_ShutdownEndsAndDeletesWarmVMs(t *testing.T) {
	p := newProcessTartProvider(t)
	p.poolSize = 1
	p.StartPool(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for len(p.pool) == 0 {
		if time.Now().After(deadline) {
			p.Shutdown(context.Background())
			t.Fatal("warm VM never became ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
	running := 0
	for _, name := range vmDirectories(t, p) {
		if vmProcessAlive(t, p, name) {
			running++
		}
	}
	if running == 0 {
		t.Fatal("test setup: the pool reports a warm VM but none is running")
	}

	p.Shutdown(context.Background())

	if got := vmDirectories(t, p); len(got) != 0 {
		t.Fatalf("warm VMs left after Shutdown: %v", got)
	}
	if !hostSlotsAllFree(p) {
		t.Fatal("host slot still held after Shutdown")
	}
}
