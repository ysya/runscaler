package controller

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/actions/scaleset"

	"github.com/ysya/runscaler/internal/provider"
)

// runnerGoneProvider watches instances that keep running while the runner
// process inside them can go missing, as a Tart VM does.
type runnerGoneProvider struct {
	mockProvider
	watchMu sync.Mutex
	reports map[string]chan error // instance ID -> what its next WaitInstance returns
}

func (p *runnerGoneProvider) reportsFor(instanceID string) chan error {
	p.watchMu.Lock()
	defer p.watchMu.Unlock()
	if p.reports == nil {
		p.reports = make(map[string]chan error)
	}
	if p.reports[instanceID] == nil {
		p.reports[instanceID] = make(chan error, 4)
	}
	return p.reports[instanceID]
}

func (p *runnerGoneProvider) WaitInstance(ctx context.Context, instanceID string) error {
	select {
	case err := <-p.reportsFor(instanceID):
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startWatchedRunner starts one runner and returns its name and instance ID.
func startWatchedRunner(t *testing.T, s *ScaleSetController, p *runnerGoneProvider) (name, instanceID string) {
	t.Helper()
	if _, err := s.HandleDesiredRunnerCount(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { idle, _ := s.InstanceCounts(); return idle == 1 }, "runner did not start")
	p.mu.Lock()
	name = p.started[0]
	p.mu.Unlock()
	return name, "instance-" + name
}

// An instance can keep running after the runner inside it has died. The
// runner looks idle, so it is removed the way an idle runner is: GitHub is
// asked first.
func TestRunnerGoneFromRunningInstanceIsRemovedAfterAskingGitHub(t *testing.T) {
	p := &runnerGoneProvider{}
	ms := &mockScaleset{}
	s := NewScaleSetController(1, 0, 1, p, ms, slog.New(slog.DiscardHandler), testFastRetry())
	defer s.Shutdown(context.Background())
	_, instanceID := startWatchedRunner(t, s, p)

	p.reportsFor(instanceID) <- provider.ErrRunnerGone

	waitFor(t, func() bool { return p.removedCount() == 1 }, "instance of the dead runner was not removed")
	if ids := ms.deregisteredIDs(); !slices.Contains(ids, 1) {
		t.Fatalf("instance was removed without asking GitHub about its runner (asked about %v)", ids)
	}
}

// The check for the runner process can be wrong, and a job can outlive the
// process that took it. When GitHub says the runner holds a job, the instance
// stays until GitHub lets the runner go.
func TestRunnerGoneFromRunningInstanceStaysWhileGitHubSaysItHoldsAJob(t *testing.T) {
	p := &runnerGoneProvider{}
	ms := &mockScaleset{removeErr: map[int]error{1: errJobStillRunning}}
	s := NewScaleSetController(1, 0, 1, p, ms, slog.New(slog.DiscardHandler), testFastRetry())
	defer s.Shutdown(context.Background())
	ctx := context.Background()
	name, instanceID := startWatchedRunner(t, s, p)
	if err := s.HandleJobStarted(ctx, &scaleset.JobStarted{JobMessageBase: scaleset.JobMessageBase{JobID: "job-1"}, RunnerName: name}); err != nil {
		t.Fatal(err)
	}

	p.reportsFor(instanceID) <- provider.ErrRunnerGone

	waitFor(t, func() bool { return slices.Contains(ms.deregisteredIDs(), 1) }, "GitHub was not asked about the runner")
	waitFor(t, func() bool {
		phase, ok := s.instances.phase(name)
		return ok && phase == instanceBusy
	}, "runner GitHub says holds a job was not kept as busy")
	if n := p.removedCount(); n != 0 {
		t.Fatalf("instance removed %d times although GitHub says its runner holds a job", n)
	}

	// The instance is still watched: once GitHub lets the runner go, the next
	// report removes it.
	ms.mu.Lock()
	delete(ms.removeErr, 1)
	ms.mu.Unlock()
	p.reportsFor(instanceID) <- provider.ErrRunnerGone
	waitFor(t, func() bool { return p.removedCount() == 1 }, "instance was not removed after GitHub let its runner go")
}
