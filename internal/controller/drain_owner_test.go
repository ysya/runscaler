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

// A start that ends while the controller is draining must leave its runner's
// removal to the drain. The drain waits for the start, then removes every
// runner one at a time and asks GitHub about each. A cleanup run by the start
// itself would be a second one beside whatever else has the runner: once the
// other has been told by GitHub that the runner holds a job and has restored
// it to busy, the start's cleanup would see nothing left to ask and destroy
// the instance.
func TestStartEndingInDrainLeavesRemovalToTheDrain(t *testing.T) {
	for _, tc := range []struct {
		name string
		// claimed marks the runner as already taken by a scale-down removal
		// that began before the drain.
		claimed bool
	}{
		{name: "runner nobody has claimed"},
		{name: "runner a scale-down already claimed", claimed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &mockProvider{}
			ms := &mockScaleset{}
			var s *ScaleSetController
			drainBegins := func() {
				if tc.claimed {
					if !s.instances.markIdleAboveTarget(0) {
						t.Error("test setup: the started runner was not idle")
					}
					if _, _, ok := s.instances.claimRemoval(time.Now()); !ok {
						t.Error("test setup: the scale-down removal could not be claimed")
					}
				}
				s.draining.Store(true)
			}
			s = NewScaleSetController(1, 0, 1, p, ms, slog.New(onLogMessage{message: "Runner started", do: drainBegins}))
			defer s.Shutdown(context.Background())

			name, err := s.startInstance(context.Background())
			if err != nil {
				t.Fatalf("start: %v", err)
			}

			if ids := ms.deregisteredIDs(); len(ids) != 0 {
				t.Fatalf("the start asked GitHub about its runner itself: %v", ids)
			}
			if n := p.removedCount(); n != 0 {
				t.Fatalf("the start removed its runner itself (%d removals)", n)
			}
			if phase, ok := s.instances.phase(name); !ok || phase != instanceRemoving {
				t.Fatalf("runner phase = %v (tracked %v), want it left removing for the drain", phase, ok)
			}
		})
	}
}
