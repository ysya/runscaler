package controller

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/ysya/runscaler/internal/capacity"
	"github.com/ysya/runscaler/internal/config"
	"github.com/ysya/runscaler/internal/provider"
)

// This test boots real Tart VMs, so it runs only where
// RUNSCALER_TEST_TART_IMAGE names an image prepared by
// scripts/prepare-tart-test-image.sh. See "Tart tests" in docs/development.md.
//
// The controllers use real Tart providers and a GitHub client that answers
// from memory; jobs are delivered by calling the job handlers.

type tartScaleSet struct {
	name string
	s    *ScaleSetController
}

// lifecycle returns the provisioning, idle, busy and removing counts.
func (ts tartScaleSet) lifecycle() [4]int {
	provisioning, idle, busy, removing := ts.s.InstanceLifecycleCounts()
	return [4]int{provisioning, idle, busy, removing}
}

func (ts tartScaleSet) onlyRunner(t *testing.T) string {
	t.Helper()
	ts.s.instances.mu.Lock()
	defer ts.s.instances.mu.Unlock()
	if len(ts.s.instances.instances) != 1 {
		t.Fatalf("scale set %s tracks %d runners, want 1", ts.name, len(ts.s.instances.instances))
	}
	for name := range ts.s.instances.instances {
		return name
	}
	return ""
}

func newTartScaleSets(t *testing.T, names ...string) []tartScaleSet {
	t.Helper()
	image := os.Getenv("RUNSCALER_TEST_TART_IMAGE")
	if image == "" {
		t.Skip("set RUNSCALER_TEST_TART_IMAGE to a prepared Tart image to run the Tart integration tests")
	}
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
		runnerDir = "/Users/admin/runscaler-test-runner" // where the preparation script puts it
	}
	level := slog.LevelWarn
	if testing.Verbose() {
		level = slog.LevelInfo
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	// The host's two macOS VM permits are shared; the process-wide limit is
	// the default, the sum of max-runners.
	host := provider.NewTartHostCoordinator(config.MaxMacOSVMsPerHost)
	broker := capacity.NewBroker(2 * len(names))
	var sets []tartScaleSet
	for _, name := range names {
		ss := config.ScaleSetConfig{RunnerImage: image, RegistrationURL: "https://github.com/example", MaxRunners: 2}
		ss.Tart.Home = home
		ss.Tart.RunnerDir = runnerDir
		ss.Tart.MTU = -1 // leave the guest's network alone
		log := logger.With("scaleSet", name)
		p := provider.NewTartProviderWithCoordinator(ss, log, host, provider.TartGuestMacOS)
		s := NewScaleSetController(1, 0, 2, p, &mockScaleset{}, log, WithCapacityAllocator(broker.Register(name, 0)))
		// Shutdown removes every VM the controller still tracks.
		t.Cleanup(func() { s.Shutdown(context.Background()) })
		sets = append(sets, tartScaleSet{name: name, s: s})
	}
	return sets
}

// waitTartScaleSets fails the test unless every scale set reaches want
// within limit.
func waitTartScaleSets(t *testing.T, sets []tartScaleSet, limit time.Duration, what string, want [4]int) {
	t.Helper()
	began := time.Now()
	for {
		reached := true
		for _, set := range sets {
			reached = reached && set.lifecycle() == want
		}
		if reached {
			t.Logf("%s after %s", what, time.Since(began).Round(time.Second))
			return
		}
		if time.Since(began) > limit {
			for _, set := range sets {
				t.Errorf("scale set %s: provisioning/idle/busy/removing = %v, want %v", set.name, set.lifecycle(), want)
			}
			t.Fatalf("not within %s: %s", limit, what)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// Two macOS scale sets share a host that runs two VMs at a time. Each runs a
// job and starts a second runner, which waits in the provider for a host
// permit. When both jobs finish, each start waits for a removal, so both scale
// sets stop for good if a removal waits for a start.
func TestTartIntegration_ScaleSetsSharingHostRecoverWhenBothJobsFinish(t *testing.T) {
	sets := newTartScaleSets(t, "x", "y")
	ctx := context.Background()

	for _, set := range sets {
		if _, err := set.s.HandleDesiredRunnerCount(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	waitTartScaleSets(t, sets, 3*time.Minute, "each scale set has one idle runner", [4]int{0, 1, 0, 0})

	runners := make(map[string]string)
	for _, set := range sets {
		runners[set.name] = set.onlyRunner(t)
		if err := set.s.HandleJobStarted(ctx, &scaleset.JobStarted{
			JobMessageBase: scaleset.JobMessageBase{JobID: "job-" + set.name},
			RunnerName:     runners[set.name],
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := set.s.HandleDesiredRunnerCount(ctx, 2); err != nil {
			t.Fatal(err)
		}
	}
	waitTartScaleSets(t, sets, 30*time.Second, "each scale set is starting a second runner", [4]int{1, 0, 1, 0})
	// Both VMs hold a permit, so each second start is now waiting for one.

	for _, set := range sets {
		if err := set.s.HandleJobCompleted(ctx, &scaleset.JobCompleted{
			JobMessageBase: scaleset.JobMessageBase{JobID: "job-" + set.name},
			RunnerName:     runners[set.name],
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := set.s.HandleDesiredRunnerCount(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	waitTartScaleSets(t, sets, 3*time.Minute, "both finished runners removed and both second runners idle", [4]int{0, 1, 0, 0})
}
