package controller

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/actions/scaleset"

	"github.com/ysya/runscaler/internal/capacity"
)

// permitProvider holds a start until it gets a permit, as the Tart provider
// does on a host that is at its VM limit. With returnOnRemove, removing an
// instance gives a permit back.
type permitProvider struct {
	permits        chan struct{}
	returnOnRemove bool

	mu       sync.Mutex
	starting []string // runner names whose start reached the provider
	removed  []string // instance IDs
}

func (p *permitProvider) StartInstance(ctx context.Context, name, _ string) (string, error) {
	p.mu.Lock()
	p.starting = append(p.starting, name)
	p.mu.Unlock()
	select {
	case <-p.permits:
		return "instance-" + name, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (p *permitProvider) RemoveInstance(_ context.Context, instanceID string) error {
	p.mu.Lock()
	p.removed = append(p.removed, instanceID)
	p.mu.Unlock()
	if p.returnOnRemove {
		p.permits <- struct{}{}
	}
	return nil
}

func (p *permitProvider) Shutdown(context.Context) {}

func (p *permitProvider) startingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.starting)
}

func (p *permitProvider) removedIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.removed)
}

// addBusyRunner adds a runner that is running the job jobID.
func addBusyRunner(t *testing.T, s *ScaleSetController, name, instanceID, jobID string) {
	t.Helper()
	s.instances.addIdle(name, instanceID)
	if err := s.HandleJobStarted(context.Background(), &scaleset.JobStarted{
		JobMessageBase: scaleset.JobMessageBase{JobID: jobID},
		RunnerName:     name,
	}); err != nil {
		t.Fatal(err)
	}
}

func completeJob(t *testing.T, s *ScaleSetController, runner, jobID string) {
	t.Helper()
	if err := s.HandleJobCompleted(context.Background(), &scaleset.JobCompleted{
		JobMessageBase: scaleset.JobMessageBase{JobID: jobID},
		RunnerName:     runner,
	}); err != nil {
		t.Fatal(err)
	}
}

func setDesired(t *testing.T, s *ScaleSetController, count int) {
	t.Helper()
	if _, err := s.HandleDesiredRunnerCount(context.Background(), count); err != nil {
		t.Fatal(err)
	}
}

// A start can take minutes: the provider may wait for host capacity, pull an
// image or boot a VM. A runner whose job finishes meanwhile must still be
// removed, because its removal may be what the start is waiting for.
func TestRemovalDoesNotWaitForStartInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &permitProvider{permits: make(chan struct{})}
		s := NewScaleSetController(1, 0, 2, p, &mockScaleset{}, slog.New(slog.DiscardHandler))
		t.Cleanup(func() { s.Shutdown(context.Background()) })
		addBusyRunner(t, s, "runner-busy", "instance-busy", "job-1")

		setDesired(t, s, 2)
		synctest.Wait()
		if got := p.startingCount(); got != 1 {
			t.Fatalf("%d starts reached the provider, want 1", got)
		}

		completeJob(t, s, "runner-busy", "job-1")
		synctest.Wait()
		if got := p.removedIDs(); !slices.Contains(got, "instance-busy") {
			t.Fatalf("removed = %v: the finished runner waits for the start in flight", got)
		}
	})
}

// Two scale sets share a host that runs two instances at a time, and the
// process-wide limit is the sum of their max-runners. Each has one runner busy
// and starts a second, which waits in the provider for host capacity. When
// both jobs finish, each start waits for a removal, so removals must not wait
// for starts.
func TestScaleSetsSharingHostLimitDoNotDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hostPermits := make(chan struct{}, 2) // both held by the busy runners
		broker := capacity.NewBroker(4)
		type scaleSet struct {
			name string
			s    *ScaleSetController
			p    *permitProvider
		}
		var sets []scaleSet
		for _, name := range []string{"x", "y"} {
			p := &permitProvider{permits: hostPermits, returnOnRemove: true}
			s := NewScaleSetController(1, 0, 2, p, &mockScaleset{}, slog.New(slog.DiscardHandler),
				WithCapacityAllocator(broker.Register(name, 0)))
			t.Cleanup(func() { s.Shutdown(context.Background()) })
			addBusyRunner(t, s, "runner-busy-"+name, "instance-busy-"+name, "job-"+name)
			sets = append(sets, scaleSet{name: name, s: s, p: p})
		}

		for _, set := range sets {
			setDesired(t, set.s, 2)
		}
		synctest.Wait()
		for _, set := range sets {
			if got := set.p.startingCount(); got != 1 {
				t.Fatalf("scale set %s: %d starts reached the provider, want 1", set.name, got)
			}
		}

		for _, set := range sets {
			completeJob(t, set.s, "runner-busy-"+set.name, "job-"+set.name)
			setDesired(t, set.s, 1)
		}
		synctest.Wait()
		for _, set := range sets {
			if got := set.p.removedIDs(); !slices.Contains(got, "instance-busy-"+set.name) {
				t.Fatalf("scale set %s: removed = %v, want its finished runner", set.name, got)
			}
			provisioning, idle, busy, removing := set.s.InstanceLifecycleCounts()
			if provisioning != 0 || idle != 1 || busy != 0 || removing != 0 {
				t.Fatalf("scale set %s: lifecycle counts = %d/%d/%d/%d, want 0/1/0/0",
					set.name, provisioning, idle, busy, removing)
			}
		}
	})
}

// Starts within one scale set stay one at a time. Providers have never been
// asked to start two instances at once, and the start-failure backoff counts
// consecutive failures.
func TestOneStartInFlightPerScaleSet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &permitProvider{permits: make(chan struct{})}
		s := NewScaleSetController(1, 0, 3, p, &mockScaleset{}, slog.New(slog.DiscardHandler))
		t.Cleanup(func() { s.Shutdown(context.Background()) })

		setDesired(t, s, 3)
		synctest.Wait()
		if got := p.startingCount(); got != 1 {
			t.Fatalf("%d starts in flight, want 1", got)
		}

		p.permits <- struct{}{}
		synctest.Wait()
		if got := p.startingCount(); got != 2 {
			t.Fatalf("%d starts reached the provider after the first finished, want 2", got)
		}
		if _, idle, _, _ := s.InstanceLifecycleCounts(); idle != 1 {
			t.Fatalf("idle = %d after the first start finished, want 1", idle)
		}
	})
}
