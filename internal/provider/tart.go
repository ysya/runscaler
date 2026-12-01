package provider

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ysya/runscaler/internal/backoff"
	"github.com/ysya/runscaler/internal/config"
	"github.com/ysya/runscaler/internal/shell"
)

// CommandRunner abstracts shell command execution for testability.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	// RunStreaming executes a command with stdout/stderr piped to the terminal.
	// Used for long-running commands where progress output is important (e.g. tart pull).
	RunStreaming(ctx context.Context, name string, args ...string) error
}

// TartCommandRunner runs tart against home, or against tart's default
// ($HOME/.tart) when home is empty.
func TartCommandRunner(home string) CommandRunner {
	if home == "" {
		return execCommandRunner{}
	}
	return execCommandRunner{extraEnv: []string{"TART_HOME=" + home}}
}

// TartVM is one entry of `tart list --format json`.
type TartVM struct {
	Name   string `json:"Name"`
	Source string `json:"Source"` // "local" for VMs, "OCI" for cached images
	State  string `json:"State"`
}

// ListTartVMs lists every VM and cached image visible through runner. extra
// narrows the listing with further `tart list` flags, such as
// "--source", "oci".
func ListTartVMs(ctx context.Context, runner CommandRunner, extra ...string) ([]TartVM, error) {
	out, err := runner.Run(ctx, "tart", append([]string{"list", "--format", "json"}, extra...)...)
	if err != nil {
		return nil, err
	}
	return decodeTartList(out)
}

func decodeTartList(out []byte) ([]TartVM, error) {
	var vms []TartVM
	if err := json.Unmarshal(out, &vms); err != nil {
		return nil, fmt.Errorf("parse tart list: %w", err)
	}
	return vms, nil
}

// execCommandRunner executes real shell commands via os/exec.
// extraEnv is appended to os.Environ() for every spawned child (e.g. TART_HOME).
type execCommandRunner struct {
	extraEnv []string
}

func (r execCommandRunner) buildCmd(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(r.extraEnv) > 0 {
		cmd.Env = append(os.Environ(), r.extraEnv...)
	}
	return cmd
}

func (r execCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := r.buildCmd(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// Tart and the guest command can both exit 1; retain stderr to tell them apart.
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitErr.Stderr = bytes.Clone(stderr.Bytes())
		}
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (r execCommandRunner) RunStreaming(ctx context.Context, name string, args ...string) error {
	cmd := r.buildCmd(ctx, name, args...)
	cmd.Stdin = os.Stdin // inherit TTY so child process detects interactive terminal
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

// runnerVM is a booted VM and the `tart run` process that keeps it up.
type runnerVM struct {
	name         string
	cancel       context.CancelFunc // cancels the `tart run` goroutine
	done         <-chan struct{}    // closed when `tart run` exits (VM died)
	slot         tartSlot           // host permit and deterministic MAC assignment
	release      sync.Once          // host slot must be returned exactly once
	watchRelease sync.Once          // one waiter for eventual stop after failed cleanup
}

// tartSlot is held until its VM is known to have stopped.
type tartSlot struct {
	index int
	macOS bool
	id    uint64
}

// TartHostCoordinator limits macOS guests and gives every Tart VM a unique
// MAC slot across all scale sets in this process.
type TartHostCoordinator struct {
	macOSPermits chan struct{}
	mu           sync.Mutex
	used         map[int]tartSlot
	nextID       uint64
}

func NewTartHostCoordinator(macOSLimit int) *TartHostCoordinator {
	if macOSLimit < 1 {
		macOSLimit = 1
	}
	c := &TartHostCoordinator{
		macOSPermits: make(chan struct{}, macOSLimit),
		used:         make(map[int]tartSlot),
	}
	for range macOSLimit {
		c.macOSPermits <- struct{}{}
	}
	return c
}

func (c *TartHostCoordinator) acquire(ctx context.Context, guest TartGuest) (tartSlot, error) {
	macOS := guest != TartGuestLinux
	if macOS {
		select {
		case <-c.macOSPermits:
		case <-ctx.Done():
			return tartSlot{}, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		if macOS {
			c.macOSPermits <- struct{}{}
		}
		return tartSlot{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	index := 0
	for {
		if _, exists := c.used[index]; !exists {
			break
		}
		index++
	}
	c.nextID++
	slot := tartSlot{index: index, macOS: macOS, id: c.nextID}
	c.used[index] = slot
	return slot, nil
}

func (c *TartHostCoordinator) release(slot tartSlot) {
	c.mu.Lock()
	if current, exists := c.used[slot.index]; !exists || current != slot {
		c.mu.Unlock()
		return
	}
	delete(c.used, slot.index)
	c.mu.Unlock()
	if slot.macOS {
		c.macOSPermits <- struct{}{}
	}
}

// softnetReservedMAC is the address Softnet keeps for its own DHCP server;
// a guest that asks for it is refused ("VM MAC address ... is reserved for
// the DHCP server"), and natMAC(0) is exactly that address.
const softnetReservedMAC = "02:00:00:00:00:01"

// softnetMAC is the fixed per-slot address of a Softnet guest: locally
// administered, unicast, stable per slot (Softnet's DHCP sees the same
// clients), and never Softnet's reserved address.
func softnetMAC(index int) string {
	for salt := 0; ; salt++ {
		digest := sha256.Sum256(fmt.Appendf(nil, "runscaler-tart/softnet/%d/%d", index, salt))
		address := net.HardwareAddr(digest[:6])
		address[0] = address[0]&0xfe | 0x02 // locally administered, unicast
		if s := address.String(); s != softnetReservedMAC {
			return s
		}
	}
}

func natMAC(index int) string {
	n := uint64(index) + 1
	return net.HardwareAddr{0x02, byte(n >> 32), byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}.String()
}

// TartProvider runs GitHub Actions runners as ephemeral Tart macOS VMs.
//
// Lifecycle per runner:
//  1. tart clone <baseImage> <name>       — APFS CoW clone (< 1 sec)
//  2. tart set <name> --cpu/--memory      — configure VM resources (if specified)
//  3. Set deterministic MAC address       — prevent DHCP lease exhaustion
//  4. tart run <name> --no-graphics       — boot VM in background goroutine
//     (--net-bridged=<interface> or --net-softnet when configured;
//     the clone in step 1 is refused below clone-min-free-gb)
//  5. tart exec <name> true               — poll until Guest Agent is ready
//  6. tart exec <name> ... run.sh         — start runner with JIT config
//  7. tart stop + tart delete on removal
type TartProvider struct {
	baseImage   string
	runnerDir   string
	home        string // TART_HOME ("" = tart default ~/.tart)
	cpu         int    // 0 = use image default
	memory      int    // MB, 0 = use image default
	guest       TartGuest
	vmSlots     chan struct{} // Linux VM bound, held until the VM is known stopped
	logger      *slog.Logger
	cmd         CommandRunner
	coordinator *TartHostCoordinator

	// cloneFloor refuses a clone below its free bytes on the filesystem of
	// TART_HOME (zero value = no floor).
	cloneFloor CloneFloor

	// Guest network, applied before each runner starts (see TartConfig).
	mtu        int      // 0 = auto, -1 = off, otherwise a fixed MTU
	dns        []string // guest resolvers; empty = keep what Tart's NAT hands out
	netBridged string   // host interface to bridge VMs to; empty = Tart's NAT
	netSoftnet bool     // boot with --net-softnet (Softnet isolation)
	// Softnet rules passed verbatim to tart run --net-softnet-allow/-block
	// (softnet --allow/--block); empty = Softnet's defaults.
	netSoftnetAllow string
	netSoftnetBlock string
	githubHost      string // the host whose route decides the auto MTU
	mtuLogMu        sync.Mutex
	lastMTULog      string // last MTU and reason logged at Info; repeats go to Debug

	// Runner start-up checks; zero means the default (see waitRunnerListening).
	runnerPoll          time.Duration
	runnerListenTimeout time.Duration
	runnerSettle        time.Duration
	// runnerWatchPoll spaces the checks WaitInstance makes on a started
	// runner; zero means defaultRunnerWatchPoll.
	runnerWatchPoll time.Duration

	// activeVMs tracks runner VMs for exit watching and cleanup.
	activeVMs typedSyncMap[string, *runnerVM]

	// vms holds every VM whose `tart run` has not returned. Shutdown ends
	// them through it, because a VM that is still booting is in no other
	// place Shutdown can reach. Shutdown sets closing before it reads vms, so
	// a VM that is stored too late to be read ends itself.
	vms     typedSyncMap[string, *runnerVM]
	closing atomic.Bool
}

// NewTartProviderWithCoordinator creates a TartProvider from scale set config.
// coordinator is shared by every Tart scale set on the host so MAC slots and
// the two-VM limit are host-wide; nil gets a private one.
func NewTartProviderWithCoordinator(ss config.ScaleSetConfig, logger *slog.Logger, coordinator *TartHostCoordinator, guest TartGuest) *TartProvider {
	if coordinator == nil {
		coordinator = NewTartHostCoordinator(config.MaxMacOSVMsPerHost)
	}
	p := &TartProvider{
		baseImage:       ss.RunnerImage,
		runnerDir:       ss.Tart.RunnerDir,
		home:            ss.Tart.Home,
		cpu:             ss.Tart.CPU,
		memory:          ss.Tart.Memory,
		guest:           guest,
		logger:          logger,
		cmd:             TartCommandRunner(ss.Tart.Home),
		coordinator:     coordinator,
		mtu:             ss.Tart.MTU,
		dns:             ss.Tart.DNS,
		netBridged:      ss.Tart.NetBridged,
		netSoftnet:      ss.Tart.NetSoftnet,
		netSoftnetAllow: ss.Tart.NetSoftnetAllow,
		netSoftnetBlock: ss.Tart.NetSoftnetBlock,
		githubHost:      registrationHost(ss.RegistrationURL),
	}
	if p.runnerDir == "" {
		p.runnerDir = config.DefaultTartRunnerDir
		if guest == TartGuestLinux {
			p.runnerDir = config.DefaultTartLinuxRunnerDir
		}
	}
	p.cloneFloor = CloneFloor{MinFreeBytes: ss.Tart.CloneMinFreeBytes()}
	if guest == TartGuestLinux {
		p.vmSlots = make(chan struct{}, max(1, ss.MaxRunners))
	}
	return p
}

// runArgs is the `tart run` command line that boots a VM.
func (p *TartProvider) runArgs(name string) []string {
	args := []string{"run", name, "--no-graphics"}
	if p.netBridged != "" {
		args = append(args, "--net-bridged="+p.netBridged)
	}
	if p.netSoftnet {
		args = append(args, "--net-softnet")
	}
	if p.netSoftnetAllow != "" {
		args = append(args, "--net-softnet-allow="+p.netSoftnetAllow)
	}
	if p.netSoftnetBlock != "" {
		args = append(args, "--net-softnet-block="+p.netSoftnetBlock)
	}
	return args
}

// EnsureImage checks if the base image exists locally, and pulls it if not.
func (p *TartProvider) EnsureImage(ctx context.Context) error {
	return EnsureTartImage(ctx, p.cmd, p.baseImage, p.logger)
}

// EnsureTartImage checks if image exists locally through runner, and pulls it
// if not. It needs no TartProvider, so a preflight can check an image without
// building one.
func EnsureTartImage(ctx context.Context, runner CommandRunner, image string, logger *slog.Logger) error {
	out, err := runner.Run(ctx, "tart", "list", "--format", "json")
	if err == nil {
		var names map[string]bool
		if names, err = tartListNames(out); err == nil && names[image] {
			logger.Debug("Base image already exists locally", slog.String("image", image))
			return nil
		}
	}
	if err != nil {
		// If list fails, try pulling anyway
		logger.Warn("Failed to list local images, will attempt pull", slog.Any("error", err))
	}

	logger.Info("Pulling base image (this may take a while on first run)...", slog.String("image", image))
	if err := runner.RunStreaming(ctx, "tart", "pull", image); err != nil {
		return fmt.Errorf("failed to pull image %s: %w", image, err)
	}
	logger.Info("Base image pulled successfully", slog.String("image", image))
	return nil
}

// bootVM clones and boots a Tart VM and waits for its Guest Agent, so the
// VM it returns is ready for a runner to be started through `tart exec`.
func (p *TartProvider) bootVM(ctx context.Context, name string) (*runnerVM, error) {
	// 0. Reserve this scale set's VM bound, then the host permit and MAC.
	if p.vmSlots != nil {
		select {
		case p.vmSlots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	slot, err := p.coordinator.acquire(ctx, p.guest)
	if err != nil {
		if p.vmSlots != nil {
			<-p.vmSlots
		}
		return nil, err
	}

	releaseSlot := func() {
		p.coordinator.release(slot)
		if p.vmSlots != nil {
			<-p.vmSlots
		}
	}
	deleteClone := func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = p.deleteVM(cleanCtx, name)
	}

	// 1. Clone base image (APFS copy-on-write, near-instant), unless the
	// disk is below the clone floor.
	if err := CloneTartVM(ctx, p.cmd, p.home, p.cloneFloor, p.baseImage, name); err != nil {
		// Tart can create the clone and still fail, for example when a
		// cancelled context kills the command, and nothing tracks that VM yet.
		// A clone the floor refused never reached Tart, and one Tart refused
		// because the name is taken left a VM that is not this start's.
		if !errors.Is(err, ErrBelowCloneFloor) && !tartCloneNameTaken(err) {
			deleteClone()
		}
		releaseSlot()
		return nil, fmt.Errorf("failed to clone VM: %w", err)
	}

	// 2. Configure VM resources (CPU/memory) if specified
	if p.cpu > 0 || p.memory > 0 {
		args := []string{"set", name}
		if p.cpu > 0 {
			args = append(args, "--cpu", strconv.Itoa(p.cpu))
		}
		if p.memory > 0 {
			args = append(args, "--memory", strconv.Itoa(p.memory))
		}
		if _, err := p.cmd.Run(ctx, "tart", args...); err != nil {
			deleteClone()
			releaseSlot()
			return nil, fmt.Errorf("failed to configure VM resources: %w", err)
		}
		p.logger.Debug("Configured VM resources",
			slog.String("name", name),
			slog.Int("cpu", p.cpu),
			slog.Int("memory", p.memory),
		)
	}

	// Check the same config that will receive the MAC, before the VM can run.
	cfg, configErr := readTartVMConfig(p.home, name)
	if configErr == nil {
		actual, err := tartGuestFromConfig(cfg)
		if err != nil || actual != p.guest {
			deleteClone()
			releaseSlot()
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("runner-image %q changed guest OS from %s to %s since startup; restart runner", p.baseImage, p.guest, actual)
		}
	} else if p.guest == TartGuestLinux {
		deleteClone()
		releaseSlot()
		return nil, configErr
	}

	// 3. Set deterministic MAC address to prevent DHCP lease exhaustion.
	//    Each slot always gets the same MAC → same DHCP lease → no IP waste.
	macErr := configErr
	if macErr == nil {
		macErr = p.writeVMMAC(ctx, name, slot.index, cfg)
	}
	if err := macErr; err != nil {
		if p.netBridged != "" {
			deleteClone()
			releaseSlot()
			return nil, fmt.Errorf("failed to configure bridged VM MAC: %w", err)
		}
		p.logger.Warn("Failed to set fixed MAC (will use random)",
			slog.String("name", name), slog.Any("error", err))
	}

	// 4. Start VM in background (tart run blocks until VM shuts down). ctx
	// bounds only this start: a drain cancels it while the VM may be running
	// a job, so the VM runs until destroyVM, RemoveInstance or Shutdown ends it.
	vmCtx, vmCancel := context.WithCancel(context.WithoutCancel(ctx))
	vmDone := make(chan struct{})
	vm := &runnerVM{name: name, cancel: vmCancel, done: vmDone, slot: slot}
	p.vms.Store(name, vm)
	go func() {
		defer vmCancel()
		defer close(vmDone)
		defer p.vms.CompareAndDelete(name, vm)
		if _, err := p.cmd.Run(vmCtx, "tart", p.runArgs(name)...); err != nil {
			if vmCtx.Err() == nil {
				p.logger.Error("VM exited unexpectedly", slog.String("name", name), slog.Any("error", err))
			}
		}
	}()
	if p.closing.Load() {
		vmCancel() // Shutdown has already ended the VMs it could see
	}

	// 5. Wait for Guest Agent to be ready (tart exec <name> true)
	if err := p.waitForExec(ctx, name); err != nil {
		p.destroyVM(vm)
		return nil, fmt.Errorf("guest agent not ready on %s: %w", name, err)
	}

	return vm, nil
}

// setVMMAC writes a deterministic MAC address to the VM's config.json.
// NAT keeps its original slot addresses. Bridged addresses incorporate the
// host interface's hardware address so separate hosts do not share that pool.
func (p *TartProvider) setVMMAC(ctx context.Context, name string, slotIdx int) error {
	cfg, err := readTartVMConfig(p.home, name)
	if err != nil {
		return err
	}
	return p.writeVMMAC(ctx, name, slotIdx, cfg)
}

func (p *TartProvider) writeVMMAC(ctx context.Context, name string, slotIdx int, cfg map[string]any) error {
	tartHome, err := TartHomeDir(p.home)
	if err != nil {
		return err
	}
	configPath := filepath.Join(tartHome, "vms", name, "config.json")

	mac := natMAC(slotIdx)
	if p.netSoftnet {
		mac = softnetMAC(slotIdx)
	}
	if p.netBridged != "" {
		out, err := p.cmd.Run(ctx, "/sbin/ifconfig", p.netBridged)
		if err != nil {
			return fmt.Errorf("read bridged host interface %q: %w", p.netBridged, err)
		}
		var hostMAC net.HardwareAddr
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "ether" {
				hostMAC, err = net.ParseMAC(fields[1])
				if err != nil {
					return fmt.Errorf("parse bridged host interface MAC: %w", err)
				}
				break
			}
		}
		if len(hostMAC) != 6 || hostMAC[0]&1 != 0 || bytes.Equal(hostMAC, []byte{0, 0, 0, 0, 0, 0}) {
			return fmt.Errorf("bridged host interface %q has no valid unicast Ethernet address", p.netBridged)
		}
		digest := sha256.Sum256(fmt.Appendf(nil, "runscaler-tart/%s/%d", hostMAC, slotIdx))
		address := net.HardwareAddr(digest[:6])
		address[0] = address[0]&0xfe | 0x02 // locally administered, unicast
		mac = address.String()
	}
	cfg["macAddress"] = mac

	out, err := json.MarshalIndent(cfg, "", "    ")
	if err != nil {
		return fmt.Errorf("marshal VM config: %w", err)
	}

	if err := os.WriteFile(configPath, out, 0644); err != nil {
		return fmt.Errorf("write VM config: %w", err)
	}

	p.logger.Debug("Set fixed MAC address",
		slog.String("name", name),
		slog.String("mac", mac),
		slog.Int("slot", slotIdx),
	)
	return nil
}

func vmExited(vm *runnerVM) bool {
	select {
	case <-vm.done:
		return true
	default:
		return false
	}
}

func (p *TartProvider) releaseVM(vm *runnerVM) {
	vm.release.Do(func() {
		p.coordinator.release(vm.slot)
		if p.vmSlots != nil {
			<-p.vmSlots
		}
	})
}

// releaseVMWhenExited keeps failed cleanup from retaining a stopped VM's
// capacity while the controller is waiting to start another instance.
func (p *TartProvider) releaseVMWhenExited(vm *runnerVM) {
	vm.watchRelease.Do(func() {
		go func() {
			<-vm.done
			p.releaseVM(vm)
		}()
	})
}

// deleteVM deletes a VM this provider cloned and has no more use for, and
// returns what `tart delete` returned. A failure is logged here, since the
// callers carry on: the VM then stays on disk, with whatever it wrote, until
// orphan cleanup removes it. A VM that is already gone is not worth a log
// line, but it is still returned as the error it was, because a caller that
// reads success as proof the VM has stopped must not get it from a guess.
func (p *TartProvider) deleteVM(ctx context.Context, name string) error {
	_, err := p.cmd.Run(ctx, "tart", "delete", name)
	if err != nil && !tartInstanceAbsent(err) {
		p.logger.Warn("Failed to delete VM; it stays on disk until orphan cleanup removes it",
			slog.String("name", name), slog.Any("error", err))
	}
	return err
}

// destroyVM stops and deletes a VM whose start failed. The slot is released
// only after the VM is known to be stopped; reusing it after failed cleanup
// could exceed the Apple host-wide two-VM limit.
func (p *TartProvider) destroyVM(vm *runnerVM) {
	vm.cancel()
	cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, stopErr := p.cmd.Run(cleanCtx, "tart", "stop", vm.name)
	deleteErr := p.deleteVM(cleanCtx, vm.name)
	if stopErr == nil || deleteErr == nil || vmExited(vm) {
		p.releaseVM(vm)
		return
	}
	p.logger.Error("VM cleanup failed; retaining host slot for safety",
		slog.String("name", vm.name),
		slog.Any("stop_error", stopErr),
		slog.Any("delete_error", deleteErr),
	)
	p.releaseVMWhenExited(vm)
}

// StartInstance boots a new VM and starts a GitHub Actions runner in it.
func (p *TartProvider) StartInstance(ctx context.Context, name string, jitConfig string) (string, error) {
	vm, err := p.bootVM(ctx, name)
	if err != nil {
		return "", err
	}

	if err := p.runRunner(ctx, vm.name, jitConfig); err != nil {
		p.destroyVM(vm)
		return "", fmt.Errorf("failed to start runner: %w", err)
	}

	p.activeVMs.Store(name, vm)
	p.logger.Debug("Runner started",
		slog.String("name", name),
		slog.String("baseImage", p.baseImage),
	)
	return name, nil
}

// RemoveInstance stops and deletes a Tart VM, releasing its VM slot.
func (p *TartProvider) RemoveInstance(ctx context.Context, instanceID string) error {
	_, stopErr := p.cmd.Run(ctx, "tart", "stop", instanceID)
	if stopErr != nil {
		p.logger.Warn("Failed to stop VM (may already be stopped)", slog.String("name", instanceID), slog.Any("error", stopErr))
	}
	_, deleteErr := p.cmd.Run(ctx, "tart", "delete", instanceID)
	if tartInstanceAbsent(deleteErr) {
		deleteErr = nil
	}
	vm, tracked := p.activeVMs.Load(instanceID)
	knownStopped := stopErr == nil || deleteErr == nil
	if tracked {
		knownStopped = knownStopped || vmExited(vm)
	}
	if tracked && !knownStopped {
		p.releaseVMWhenExited(vm)
	}
	if tracked && knownStopped {
		if vm, ok := p.activeVMs.LoadAndDelete(instanceID); ok {
			vm.cancel()
			p.releaseVM(vm)
		}
	}
	if deleteErr != nil {
		return fmt.Errorf("failed to delete VM %s: %w", instanceID, deleteErr)
	}
	return nil
}

// tartInstanceAbsent recognizes the stable classes of "already gone" errors
// emitted by Tart and its storage layer. CommandRunner preserves stderr in the
// wrapped error, so matching here keeps RemoveInstance idempotent without
// hiding permission, corruption, or cancellation failures.
func tartInstanceAbsent(err error) bool {
	if err == nil {
		return false
	}
	// A `tart` that could not be run reports "executable file not found",
	// which says nothing about any VM.
	var notRun *exec.Error
	if errors.As(err, &notRun) {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "not found") ||
		strings.Contains(message, "does not exist") ||
		strings.Contains(message, "doesn't exist") ||
		strings.Contains(message, "no such virtual machine") ||
		strings.Contains(message, "could not find")
}

// tartCloneNameTaken recognizes Tart refusing a clone because a VM of that
// name exists ("already exists, use --overwrite to replace it").
func tartCloneNameTaken(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "already exists")
}

// A started runner is checked on this schedule for as long as its VM is
// watched. It counts as gone after runnerGoneAfter checks in a row found no
// runner process: the runner is briefly absent while it restarts to update
// itself. Each check is a `tart exec` round trip, bounded by
// runnerCheckTimeout.
//
// A check that could not reach the guest counts as neither. A guest that
// stays unreachable would hide a dead runner for good, so after
// runnerUncheckedAfter such checks in a row, about five minutes, the runner
// is reported as well. Reporting is safe to do on little evidence: the
// caller asks GitHub before it removes anything.
const (
	defaultRunnerWatchPoll = 20 * time.Second
	runnerGoneAfter        = 3
	runnerUncheckedAfter   = 15
	runnerCheckTimeout     = 10 * time.Second
)

// WaitInstance returns nil once the VM has stopped, and ErrRunnerGone once the
// runner inside a VM that still runs is gone or can no longer be checked. A VM
// keeps running when its
// runner dies, so watching the VM alone would count a dead idle runner as
// capacity for good. The two results differ because only a stopped VM is
// certain to hold no job. The VM is left running: removing it is the caller's
// decision.
func (p *TartProvider) WaitInstance(ctx context.Context, instanceID string) error {
	vm, ok := p.activeVMs.Load(instanceID)
	if !ok {
		return fmt.Errorf("unknown Tart VM %s", instanceID)
	}
	poll := time.NewTicker(cmp.Or(p.runnerWatchPoll, defaultRunnerWatchPoll))
	defer poll.Stop()
	missing, unchecked := 0, 0
	for {
		select {
		case <-vm.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
		checkCtx, cancel := context.WithTimeout(ctx, runnerCheckTimeout)
		alive, err := p.runnerAlive(checkCtx, instanceID)
		cancel()
		switch {
		case err != nil:
			// The guest could not be asked, which says nothing about the runner.
			unchecked++
		case alive:
			missing, unchecked = 0, 0
		default:
			missing++
			unchecked = 0
		}
		if missing >= runnerGoneAfter {
			p.logger.Warn("Runner process is gone while its VM still runs", slog.String("name", instanceID))
			return ErrRunnerGone
		}
		if unchecked >= runnerUncheckedAfter {
			p.logger.Warn("Runner could not be checked for a while; its VM still runs",
				slog.String("name", instanceID), slog.Int("failedChecks", unchecked), slog.Any("error", err))
			return ErrRunnerGone
		}
	}
}

// vmExitGrace is how long Shutdown waits for the `tart run` processes it
// killed to be gone. The kill does not wait for the guest, so this is short,
// and it is not taken from ctx: removals that hung may have used ctx up.
const vmExitGrace = 5 * time.Second

// Shutdown ends every VM that is still running. A VM outlives the context
// that started it, so nothing else ends one that was never removed, whose
// removal failed, or whose start has not returned.
func (p *TartProvider) Shutdown(ctx context.Context) {
	p.activeVMs.Range(func(name string, vm *runnerVM) bool {
		if !vmExited(vm) {
			p.logger.Warn("Stopping VM still running at shutdown", slog.String("name", name))
		}
		return true
	})
	p.closing.Store(true)
	var running []*runnerVM
	p.vms.Range(func(_ string, vm *runnerVM) bool {
		vm.cancel()
		running = append(running, vm)
		return true
	})

	// Returning lets the process exit, and a `tart run` that is still being
	// killed then would outlive it.
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), vmExitGrace)
	defer cancel()
	for _, vm := range running {
		select {
		case <-vm.done:
			p.releaseVM(vm)
		case <-grace.Done():
			p.logger.Error("VM process still running at shutdown", slog.String("name", vm.name))
			p.releaseVMWhenExited(vm)
		}
	}
}

// waitForExec polls `tart exec <name> true` until the Guest Agent is ready.
// This replaces the old waitForIP + waitForSSH flow — tart exec uses Virtio
// gRPC, bypassing the network stack entirely.
// Guest-agent polling after a VM boots: 1s doubling to 5s, for up to two
// minutes.
const (
	guestAgentPollInitial = time.Second
	guestAgentPollMax     = 5 * time.Second
	guestAgentTimeout     = 2 * time.Minute
)

func (p *TartProvider) waitForExec(ctx context.Context, name string) error {
	deadline := time.Now().Add(guestAgentTimeout)
	for attempt := 1; ; attempt++ {
		_, err := p.cmd.Run(ctx, "tart", "exec", name, "true")
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout after %s waiting for guest agent on %s: %w", guestAgentTimeout, name, err)
		}
		wait := backoff.Exponential(attempt, guestAgentPollInitial, guestAgentPollMax)
		p.logger.Debug("Guest agent not ready, retrying",
			slog.String("name", name),
			slog.Duration("retry_in", wait),
		)
		if err := backoff.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// tartListNames returns the names in `tart list --format json` output. Match
// against these rather than the raw output: tart's JSON escapes "/", so an
// OCI reference never appears verbatim, and a substring test would also take
// "macos-base-old" for "macos-base".
func tartListNames(out []byte) (map[string]bool, error) {
	entries, err := decodeTartList(out)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		names[e.Name] = true
	}
	return names, nil
}

// runRunner starts the GitHub Actions runner inside the VM via `tart exec`.
// runnerStartCmd builds the shell command that launches the runner from the
// JIT config staged at /tmp/jitconfig.
//
// The read and the delete both happen in the foreground, before the runner is
// backgrounded. Putting `rm` after the `&` instead is a race: everything left
// of `&` runs in an async subshell, so the command substitution reading the
// file can lose to the foreground `rm`. The runner then starts with an empty
// ACTIONS_RUNNER_INPUT_JITCONFIG and dies with "Not configured", leaving the
// job queued forever.
//
// Deleting the file still matters — the JIT config is a registration
// credential that should not outlive startup — so it is removed here, once
// its value is safely held in a shell variable that the background subshell
// inherits.
func runnerStartCmd(runScript, jitPath string) string {
	return fmt.Sprintf(
		"JIT=$(cat %[2]s); rm -f %[2]s; "+
			"ACTIONS_RUNNER_INPUT_JITCONFIG=\"$JIT\" nohup %[1]s > /tmp/runner.log 2>&1 &",
		shell.Quote(runScript), shell.Quote(jitPath),
	)
}

// jitConfigPath is where the JIT config is staged inside the VM before the
// runner is started. It is deleted as soon as its value has been read.
const jitConfigPath = "/tmp/jitconfig"

func writeJITCmd(path, jitConfig string) string {
	return fmt.Sprintf("umask 077; printf %%s %s > %s", shell.Quote(jitConfig), shell.Quote(path))
}

// secretFreeError is an error whose text has had secrets removed. It still
// unwraps to the original, so errors.Is and errors.As see the same cause.
type secretFreeError struct {
	err  error
	text string
}

func (e *secretFreeError) Error() string { return e.text }
func (e *secretFreeError) Unwrap() error { return e.err }

// withoutSecrets returns err with every secret cut out of its text. Name the
// longest secret first when one contains another.
func withoutSecrets(err error, secrets ...string) error {
	text := err.Error()
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return &secretFreeError{err: err, text: text}
}

// Uses Virtio gRPC (Guest Agent) instead of SSH — no network dependency.
func (p *TartProvider) runRunner(ctx context.Context, vmName, jitConfig string) error {
	// Before the runner first dials GitHub, so it starts on the network
	// settings the host needs now.
	p.configureGuestNetwork(ctx, vmName)

	// Verify runner binary exists before attempting to start
	runScript := p.runnerDir + "/run.sh"
	if _, err := p.cmd.Run(ctx, "tart", "exec", vmName, "test", "-x", runScript); err != nil {
		return fmt.Errorf("runner not found at %s on %s: %w", runScript, vmName, err)
	}

	// Quote the complete payload instead of embedding it in a heredoc, whose
	// delimiter could otherwise be injected by a malicious response.
	writeJIT := writeJITCmd(jitConfigPath, jitConfig)
	if _, err := p.cmd.Run(ctx, "tart", "exec", vmName, "sh", "-c", writeJIT); err != nil {
		// A failed command reports its arguments, and this one carries the
		// JIT config, which registers a runner with GitHub.
		return fmt.Errorf("failed to write JIT config on %s: %w", vmName, withoutSecrets(err, writeJIT, jitConfig))
	}

	if _, err := p.cmd.Run(ctx, "tart", "exec", vmName, "sh", "-c", runnerStartCmd(runScript, jitConfigPath)); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			// A drain cancelled the start while this command was in flight. It
			// may have run in the guest without its reply reaching the host,
			// so a runner may be up. Hand the VM over, as below.
			return nil
		}
		return fmt.Errorf("failed to start runner on %s: %w", vmName, err)
	}

	// Hand the VM over only once the runner holds a session with GitHub. A
	// runner that dies or never connects leaves the VM running, so nothing
	// else would notice while its job stays queued.
	err := p.waitRunnerListening(ctx, vmName)
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		// A drain cancelled the wait, not the runner: it is started and may
		// have taken a job since the last check. Hand the VM over, so the
		// caller removes it only after GitHub has said the runner is idle.
		return nil
	}
	return err
}

// defaultRunnerPoll spaces the readiness checks while a runner starts. Each
// one is a `tart exec` round trip, so Tart polls less often than Docker.
const defaultRunnerPoll = 2 * time.Second

// waitRunnerListening polls until the runner prints "Listening for Jobs",
// then checks that it survives its first poll for messages. Errors carry the
// runner's own explanation, since the VM is deleted right after.
func (p *TartProvider) waitRunnerListening(ctx context.Context, vmName string) error {
	poll := cmp.Or(p.runnerPoll, defaultRunnerPoll)
	timeout := cmp.Or(p.runnerListenTimeout, config.DefaultReadyTimeout)
	deadline := time.Now().Add(timeout)
	for {
		if err := backoff.Sleep(ctx, poll); err != nil {
			return err
		}
		alive, err := p.runnerAlive(ctx, vmName)
		if err != nil && ctx.Err() != nil {
			return fmt.Errorf("runner readiness check failed on %s: %w", vmName, err)
		}
		// A check that could not reach the guest says nothing about the
		// runner, which may be connecting right now. Keep looking for its
		// ready line; the timeout below ends a start that never shows one.
		if err == nil && !alive {
			// Guest-agent startup and Runner.Listener creation are asynchronous.
			// A missing process before any log exists is not evidence of failure.
			if log := p.runnerLogTail(ctx, vmName); strings.TrimSpace(log) != "" {
				return fmt.Errorf("runner process exited on %s before connecting to GitHub; runner log:\n%s", vmName, log)
			}
		}
		if _, err := p.cmd.Run(ctx, "tart", "exec", vmName, "grep", "-q", readyMarker, "/tmp/runner.log"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("runner on %s did not connect to GitHub within %s; newest runner diagnostics:\n%s",
				vmName, timeout, p.runnerDiagTail(ctx, vmName))
		}
	}

	if err := backoff.Sleep(ctx, cmp.Or(p.runnerSettle, defaultReadySettle)); err != nil {
		return err
	}
	alive, err := p.runnerAlive(ctx, vmName)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("runner readiness check failed on %s after connecting to GitHub: %w", vmName, err)
		}
		// The runner is online and may hold a job by now. A check that could
		// not reach the guest says nothing about it, so the VM is handed over:
		// WaitInstance keeps checking the runner, and whoever removes the VM
		// asks GitHub first.
		p.logger.Warn("Could not check the runner after it connected to GitHub; keeping its VM",
			slog.String("name", vmName), slog.Any("error", err))
		return nil
	}
	if !alive {
		return fmt.Errorf("runner process exited on %s right after connecting to GitHub; runner log:\n%s",
			vmName, p.runnerLogTail(ctx, vmName))
	}
	return nil
}

func (p *TartProvider) runnerAlive(ctx context.Context, vmName string) (bool, error) {
	_, err := p.cmd.Run(ctx, "tart", "exec", vmName, "pgrep", "-f", "Runner.Listener")
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ExitCode() == 1 && len(bytes.TrimSpace(exitErr.Stderr)) == 0 {
			return false, nil
		}
		return false, err
	}
	if marker := strings.LastIndex(err.Error(), "exit status "); marker >= 0 {
		fields := strings.Fields(err.Error()[marker+len("exit status "):])
		if len(fields) > 0 {
			codeText := strings.TrimSuffix(fields[0], ":")
			if code, parseErr := strconv.Atoi(codeText); parseErr == nil && code == 1 && len(fields) == 1 {
				return false, nil
			}
		}
	}
	return false, err
}

func (p *TartProvider) runnerLogTail(ctx context.Context, vmName string) string {
	out, _ := p.cmd.Run(ctx, "tart", "exec", vmName, "tail", "-20", "/tmp/runner.log")
	return strings.TrimSpace(string(out))
}

// runnerDiagTail returns the end of the newest Runner_*.log, where the
// runner records the connection failures it never prints to its stdout.
func (p *TartProvider) runnerDiagTail(ctx context.Context, vmName string) string {
	dir := p.runnerDir + "/_diag"
	out, err := p.cmd.Run(ctx, "tart", "exec", vmName, "ls", "-t", dir)
	if err != nil {
		return fmt.Sprintf("(could not list %s: %v)", dir, err)
	}
	for _, name := range strings.Fields(string(out)) { // ls -t lists newest first
		if strings.HasPrefix(name, "Runner_") && strings.HasSuffix(name, ".log") {
			tail, _ := p.cmd.Run(ctx, "tart", "exec", vmName, "tail", "-n", "20", dir+"/"+name)
			return strings.TrimSpace(string(tail))
		}
	}
	return fmt.Sprintf("(no Runner_*.log in %s)", dir)
}
