package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// argvErrorRunner fails the command that writes the JIT config the way the
// real command runner fails: with the command's whole argv in the error.
type argvErrorRunner struct {
	*liveVMRunner
	failure error
}

func (r *argvErrorRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "tart" && len(args) > 4 && args[0] == "exec" && args[2] == "sh" && strings.Contains(args[4], "printf") {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), r.failure, "sh: /tmp/jitconfig: No space left on device")
	}
	return r.liveVMRunner.Run(ctx, name, args...)
}

// The JIT config registers a runner with GitHub. The command that writes it
// into the guest carries it as an argument, and a failed command reports its
// arguments, so the error the controller logs must not repeat it.
func TestTartProvider_FailedJITWriteDoesNotReportTheJITConfig(t *testing.T) {
	const jitConfig = "c2VjcmV0LWppdC1jb25maWc="
	failure := errors.New("exit status 1")
	p, live := newLiveVMProvider(nil)
	p.cmd = &argvErrorRunner{liveVMRunner: live, failure: failure}

	_, err := p.StartInstance(context.Background(), "runner-abc", jitConfig)
	if err == nil {
		t.Fatal("StartInstance() succeeded although the JIT config could not be written")
	}
	if strings.Contains(err.Error(), jitConfig) {
		t.Fatalf("error repeats the JIT config: %v", err)
	}
	if !strings.Contains(err.Error(), "No space left on device") {
		t.Fatalf("error lost the reason the write failed: %v", err)
	}
	if !errors.Is(err, failure) {
		t.Fatalf("error no longer wraps the command's failure: %v", err)
	}
}
