package controller

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/ysya/runscaler/internal/provider"
)

// runnerGoneProvider watches instances that keep running while the runner
// process inside them can go missing, as a Tart VM does.
type runnerGoneProvider struct {
	mockProvider
	watchMu sync.Mutex
	reports map[string]chan error // instance ID -> what its next WaitInstance returns
	// askedFirst, when set, is called as an instance is removed and reports
	// whether GitHub had been asked by then.
	askedFirst     func() bool
	removedUnasked atomic.Int32
}

func (p *runnerGoneProvider) RemoveInstance(ctx context.Context, instanceID string) error {
	if p.askedFirst != nil && !p.askedFirst() {
		p.removedUnasked.Add(1)
	}
	return p.mockProvider.RemoveInstance(ctx, instanceID)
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
	ms := &mockScaleset{}
	p := &runnerGoneProvider{askedFirst: func() bool { return slices.Contains(ms.deregisteredIDs(), 1) }}
	s := NewScaleSetController(1, 0, 1, p, ms, slog.New(slog.DiscardHandler), testFastRetry())
	defer s.Shutdown(context.Background())
	_, instanceID := startWatchedRunner(t, s, p)

	p.reportsFor(instanceID) <- provider.ErrRunnerGone

	waitFor(t, func() bool { return p.removedCount() == 1 }, "instance of the dead runner was not removed")
	if p.removedUnasked.Load() != 0 {
		t.Fatal("instance was removed before GitHub had been asked about its runner")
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

// gatedScaleset holds every question to GitHub about a runner until released.
type gatedScaleset struct {
	mockScaleset
	asked   chan struct{}
	release chan struct{}
}

func (g *gatedScaleset) RemoveRunner(ctx context.Context, runnerID int64) error {
	select {
	case g.asked <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return g.mockScaleset.RemoveRunner(ctx, runnerID)
}

// A runner that looks idle is removed only after GitHub has been asked, and
// GitHub can answer that it holds a job. If the instance stops by itself
// while that question is open, nothing can be running in it any more: it must
// be removed whatever GitHub answers, not restored to busy and then never
// looked at again.
func TestInstanceThatStopsWhileGitHubIsAskedIsRemovedAnyway(t *testing.T) {
	b := &watcherProvider{waits: make(map[string]chan struct{})}
	gs := &gatedScaleset{
		mockScaleset: mockScaleset{removeErr: map[int]error{1: errJobStillRunning}},
		asked:        make(chan struct{}, 1),
		release:      make(chan struct{}),
	}
	s := NewScaleSetController(1, 0, 1, b, gs, slog.New(slog.DiscardHandler), testFastRetry())
	defer s.Shutdown(context.Background())
	ctx := context.Background()
	if _, err := s.HandleDesiredRunnerCount(ctx, 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { idle, _ := s.InstanceCounts(); return idle == 1 }, "runner did not start")

	// Scale down: the removal asks GitHub and waits for the answer.
	if _, err := s.HandleDesiredRunnerCount(ctx, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gs.asked:
	case <-time.After(2 * time.Second):
		t.Fatal("scale-down did not ask GitHub about the runner")
	}

	b.crashFirst() // the instance stops by itself
	waitFor(t, func() bool {
		s.desiredMu.Lock()
		defer s.desiredMu.Unlock()
		return s.demandStale // set when an exit is recorded
	}, "the stop of the instance was not recorded while GitHub was being asked")
	close(gs.release) // GitHub: the runner holds a job

	waitFor(t, func() bool { return b.removedCount() == 1 }, "stopped instance was kept because GitHub said its runner holds a job")
	if provisioning, idle, busy, removing := s.InstanceLifecycleCounts(); provisioning+idle+busy+removing != 0 {
		t.Fatalf("instances left: provisioning %d idle %d busy %d removing %d", provisioning, idle, busy, removing)
	}
}
