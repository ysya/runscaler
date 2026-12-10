package cachestore

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ysya/runscaler/internal/provider"
)

// fakeCommandRunner implements provider.CommandRunner for tartStore's
// Measure tests: one canned Run() result plus its last invocation. The
// prune tests in tart_prune_test.go use scriptedRunner instead.
type fakeCommandRunner struct {
	output []byte
	err    error

	lastName string
	lastArgs []string
}

func (f *fakeCommandRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.lastName = name
	f.lastArgs = args
	return f.output, f.err
}

func (f *fakeCommandRunner) RunStreaming(ctx context.Context, name string, args ...string) error {
	_, err := f.Run(ctx, name, args...)
	return err
}

func TestTartStore_PathFollowsTartHome(t *testing.T) {
	s := NewTartStore(nil, TartConfig{Enabled: true, Home: "/Volumes/FrankData/tart"})
	if s.Path() != "/Volumes/FrankData/tart" {
		t.Errorf("Path() = %q, want the configured TART_HOME — usage counts "+
			"against that filesystem, not the system disk", s.Path())
	}
}

// TestTartStore_PathResolutionOrder pins the three-level TART_HOME
// resolution Path() must share with internal/provider/tart.go's setVMMAC,
// in the same order: cfg.Home, then the TART_HOME environment variable,
// then tart's own default ($HOME/.tart). Dropping or reordering any level
// makes this store report a path tart itself never reads or writes from,
// which breaks the disk guard's per-filesystem grouping (see Path()'s doc
// comment).
func TestTartStore_PathResolutionOrder(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	tests := []struct {
		name    string
		cfgHome string
		envHome string
		want    string
	}{
		{
			name:    "cfg.Home wins even when TART_HOME env is also set",
			cfgHome: "/Volumes/FrankData/tart",
			envHome: "/env/tart/home",
			want:    "/Volumes/FrankData/tart",
		},
		{
			name:    "TART_HOME env used when cfg.Home is empty",
			cfgHome: "",
			envHome: "/env/tart/home",
			want:    "/env/tart/home",
		},
		{
			name:    "falls through to $HOME/.tart when both are empty",
			cfgHome: "",
			envHome: "",
			want:    filepath.Join(homeDir, ".tart"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TART_HOME", tt.envHome)
			s := NewTartStore(nil, TartConfig{Enabled: true, Home: tt.cfgHome})
			if got := s.Path(); got != tt.want {
				t.Errorf("Path() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTartStore_NameKindEnabled(t *testing.T) {
	s := NewTartStore(nil, TartConfig{Enabled: true, Home: "/Volumes/FrankData/tart"})
	if s.Name() != "tart-cache" {
		t.Errorf("Name() = %q, want %q", s.Name(), "tart-cache")
	}
	if s.Kind() != KindCache {
		t.Errorf("Kind() = %v, want KindCache", s.Kind())
	}
	if !s.Enabled() {
		t.Error("Enabled() = false, want true")
	}
}

// TestTartStore_Tier4NeverWipesWholesale pins that Tier4 is a deliberate
// no-op for this store (see the Tier4 case in tartStore.Reclaim):
// re-pulling a 140 GB macOS image is far more expensive than any disk
// pressure a wholesale wipe would relieve, and tart prune (Tier2) already
// applies its own LRU.
func TestTartStore_Tier4NeverWipesWholesale(t *testing.T) {
	s := NewTartStore(nil, TartConfig{
		Enabled: true, Home: "/Volumes/FrankData/tart", MaxAge: 24 * time.Hour, BudgetGB: 50,
	})

	freed, err := s.Reclaim(context.Background(), Tier4)
	if err != nil || freed != 0 {
		t.Errorf("Reclaim(Tier4) = (%d, %v), want (0, nil) — Tart images are never wiped wholesale", freed, err)
	}
}

func TestTartStore_Tier1AndTier3AreNoOps(t *testing.T) {
	s := NewTartStore(nil, TartConfig{
		Enabled: true, Home: "/Volumes/FrankData/tart", MaxAge: 24 * time.Hour, BudgetGB: 50,
	})

	for _, tier := range []Tier{Tier1, Tier3} {
		freed, err := s.Reclaim(context.Background(), tier)
		if err != nil || freed != 0 {
			t.Errorf("Reclaim(%v) should be a no-op, got freed=%d err=%v", tier, freed, err)
		}
	}
}

// TestTartStore_Tier2ReclaimsRegardlessOfEnabled pins that the disk guard
// reclaims through this store even when its periodic sweep is disabled
// (see store.go's Enabled doc comment): the guard calls Reclaim on a
// disabled store exactly like an enabled one, so Tier2 must not gate on
// cfg.Enabled — only cmd/runner's periodic sweeper respects Enabled(), by
// never launching the goroutine that would call this method in the first
// place. Tier4 stays a no-op regardless (see
// TestTartStore_Tier4NeverWipesWholesale) — that decision is about the
// tier itself, not Enabled().
func TestTartStore_Tier2ReclaimsRegardlessOfEnabled(t *testing.T) {
	s := NewTartStore(nil, TartConfig{
		Enabled: false, Home: "/Volumes/FrankData/tart", // MaxAge/BudgetGB both 0
	})

	// With MaxAge/BudgetGB both 0 the prune has no criterion and runs no
	// command, so a nil runner proves Reclaim reached the Tier2 branch (not
	// skipped for being disabled) without touching `tart`.
	freed, err := s.Reclaim(context.Background(), Tier2)
	if err != nil {
		t.Fatalf("Reclaim(Tier2) error: %v", err)
	}
	if freed != 0 {
		t.Errorf("Reclaim(Tier2) = %d, want 0", freed)
	}
}

// TestTartStore_Tier2WithoutCriteriaRunsNothing pins that a Tier2 reclaim
// with neither max-age nor budget issues no command at all: `tart prune`
// requires a criterion, so an unconfigured store is a quiet no-op rather
// than an error (the command itself is covered in tart_prune_test.go).
func TestTartStore_Tier2WithoutCriteriaRunsNothing(t *testing.T) {
	s := NewTartStore(nil, TartConfig{Enabled: true, Home: "/Volumes/FrankData/tart"}) // MaxAge/BudgetGB both 0

	freed, err := s.Reclaim(context.Background(), Tier2)
	if err != nil {
		t.Fatalf("Reclaim(Tier2) error: %v", err)
	}
	if freed != 0 {
		t.Errorf("Reclaim(Tier2) = %d, want 0", freed)
	}
}

// du -sk is the form both macOS and GNU du accept; it reports 1024-byte
// blocks, so 123456 of them are 126418944 bytes.
func TestTartStore_Measure(t *testing.T) {
	runner := &fakeCommandRunner{output: []byte("123456\t/Volumes/FrankData/tart/cache\n")}
	s := NewTartStore(runner, TartConfig{Enabled: true, Home: "/Volumes/FrankData/tart"})

	got, err := s.Measure(context.Background())
	if err != nil {
		t.Fatalf("Measure() error: %v", err)
	}
	if got != 126418944 {
		t.Errorf("Measure() = %d, want 126418944", got)
	}
	if runner.lastName != "du" {
		t.Errorf("Measure() ran %q, want du", runner.lastName)
	}
	wantArgs := []string{"-sk", "/Volumes/FrankData/tart/cache"}
	if !reflect.DeepEqual(runner.lastArgs, wantArgs) {
		t.Errorf("Measure() args = %v, want %v", runner.lastArgs, wantArgs)
	}
}

// The store runs du on the host, which on a Tart host is macOS's du, not
// GNU's. This measures a real directory with whatever du the test host has.
func TestTartStore_MeasureReadsRealDiskUsage(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, "cache")
	if err := os.Mkdir(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	// Random bytes, so a compressing filesystem cannot shrink the megabyte.
	payload := make([]byte, 1<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "layer"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewTartStore(provider.TartCommandRunner(""), TartConfig{Enabled: true, Home: home})

	got, err := s.Measure(context.Background())
	if err != nil {
		t.Fatalf("Measure() error: %v", err)
	}
	if got < 1<<20 || got >= 2<<20 {
		t.Errorf("Measure() = %d bytes for a 1 MiB cache, want between 1 and 2 MiB", got)
	}
}

func TestTartStore_Measure_UsesDefaultHomeWhenUnset(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("TART_HOME", "") // isolate from whatever the test host has exported
	runner := &fakeCommandRunner{output: []byte("42\t/cache\n")}
	s := NewTartStore(runner, TartConfig{Enabled: true})

	if _, err := s.Measure(context.Background()); err != nil {
		t.Fatalf("Measure() error: %v", err)
	}
	want := filepath.Join(tmp, ".tart", "cache")
	if len(runner.lastArgs) != 2 || runner.lastArgs[1] != want {
		t.Errorf("Measure() args = %v, want [-sk %s]", runner.lastArgs, want)
	}
}

func TestTartStore_Measure_PropagatesParseError(t *testing.T) {
	runner := &fakeCommandRunner{output: []byte("not a number\n")}
	s := NewTartStore(runner, TartConfig{Enabled: true, Home: "/Volumes/FrankData/tart"})

	if _, err := s.Measure(context.Background()); err == nil {
		t.Error("Measure() error = nil, want a parse error for unparseable du output")
	}
}

func TestTartStore_Measure_PropagatesRunError(t *testing.T) {
	runner := &fakeCommandRunner{err: context.DeadlineExceeded}
	s := NewTartStore(runner, TartConfig{Enabled: true, Home: "/Volumes/FrankData/tart"})

	if _, err := s.Measure(context.Background()); err == nil {
		t.Error("Measure() error = nil, want the du command's error propagated")
	}
}
