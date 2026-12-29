package provider

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/uuid"
	dockerclient "github.com/moby/moby/client"

	"github.com/ysya/runscaler/internal/config"
)

// Exercise the real provider and listener without registering a runner. Only
// replace the listener's "run" argument, leaving the isolation settings intact.
type versionOnlyClient struct{ *dockerclient.Client }

func (c versionOnlyClient) ContainerCreate(ctx context.Context, opts dockerclient.ContainerCreateOptions) (dockerclient.ContainerCreateResult, error) {
	if opts.Config == nil || !slices.Equal([]string(opts.Config.Entrypoint), []string{windowsListener}) ||
		!slices.Equal([]string(opts.Config.Cmd), []string{"run"}) {
		return dockerclient.ContainerCreateResult{}, errors.New("unexpected Windows runner command")
	}
	opts.Config.Cmd = []string{"--version"}
	return c.Client.ContainerCreate(ctx, opts)
}

func TestDockerHyperVIntegration(t *testing.T) {
	if os.Getenv("RUNSCALER_HYPERV_INTEGRATION") != "1" {
		t.Skip("build runscaler-windows:local and set RUNSCALER_HYPERV_INTEGRATION=1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	client, err := dockerclient.New(dockerclient.WithHost(config.WindowsDockerSocket))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ping, err := client.Ping(ctx, dockerclient.PingOptions{NegotiateAPIVersion: true})
	if err != nil || ping.OSType != "windows" {
		t.Fatalf("expected a Windows engine, got %q: %v", ping.OSType, err)
	}
	p := NewDockerProvider(hyperVScaleSet(), versionOnlyClient{client}, slog.Default())
	id, err := p.StartInstance(ctx, "runscaler-hyperv-test-"+uuid.NewString(), "synthetic-jit")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := p.RemoveInstance(cleanup, id); err != nil {
			t.Errorf("remove test runner: %v", err)
		}
		if _, err := client.ContainerInspect(cleanup, id, dockerclient.ContainerInspectOptions{}); !cerrdefs.IsNotFound(err) {
			t.Errorf("expected test runner to be gone, got %v", err)
		}
	})
	if err := p.WaitInstance(ctx, id); err != nil {
		t.Fatal(err)
	}
	result, err := client.ContainerInspect(ctx, id, dockerclient.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := result.Container
	if c.State == nil || c.State.Running || c.State.ExitCode != 0 {
		t.Fatalf("Runner.Listener --version failed: %+v", c.State)
	}
	if c.HostConfig == nil || c.HostConfig.Isolation != "hyperv" || c.HostConfig.CPUCount != 2 ||
		c.HostConfig.Memory != 4096<<20 || c.HostConfig.Privileged || len(c.Mounts) != 0 ||
		c.Config == nil || c.Config.User != windowsRunnerUser || c.Config.Labels[hyperVRunnerLabel] != "true" ||
		c.Config.Labels[ManagedByLabel] != ManagedByValue {
		t.Fatal("unexpected isolation, resource limits, user, mounts or ownership on the Windows runner")
	}
}
