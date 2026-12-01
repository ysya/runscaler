package controller

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

// onLogMessage runs do when the controller logs message, which places a test
// at that exact point of a start.
type onLogMessage struct {
	message string
	do      func()
}

func (h onLogMessage) Enabled(context.Context, slog.Level) bool { return true }
func (h onLogMessage) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h onLogMessage) WithGroup(string) slog.Handler            { return h }
func (h onLogMessage) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.message {
		h.do()
	}
	return nil
}

// A start publishes its runner as idle before it returns. A scale-down can
// claim that runner's removal in between, and a drain can begin right after.
// The claimed removal asks GitHub whether the runner holds a job. The start
// must not run a second cleanup beside it: once the first has restored the
// runner to busy, the second would see nothing left to ask and destroy it.
func TestStartEndingInDrainLeavesRunnerToTheRemovalThatOwnsIt(t *testing.T) {
	p := &mockProvider{}
	ms := &mockScaleset{}
	var s *ScaleSetController
	claimedByScaleDown := func() {
		if !s.instances.markIdleAboveTarget(0) {
			t.Error("test setup: the started runner was not idle")
		}
		if _, _, ok := s.instances.claimRemoval(time.Now()); !ok {
			t.Error("test setup: the scale-down removal could not be claimed")
		}
		s.draining.Store(true)
	}
	s = NewScaleSetController(1, 0, 1, p, ms, slog.New(onLogMessage{message: "Runner started", do: claimedByScaleDown}))
	defer s.Shutdown(context.Background())

	name, err := s.startInstance(context.Background())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	if ids := ms.deregisteredIDs(); len(ids) != 0 {
		t.Fatalf("the start asked GitHub about a runner whose removal it does not own: %v", ids)
	}
	if n := p.removedCount(); n != 0 {
		t.Fatalf("the start removed a runner whose removal it does not own (%d removals)", n)
	}
	if phase, ok := s.instances.phase(name); !ok || phase != instanceRemoving {
		t.Fatalf("runner phase = %v (tracked %v), want it left removing for its owner", phase, ok)
	}
}
