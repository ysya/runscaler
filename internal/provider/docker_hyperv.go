package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	dockerclient "github.com/moby/moby/client"
)

const (
	hyperVRunnerLabel = "runscaler.windows-hyperv"
	windowsRunnerUser = "ContainerUser"
	windowsListener   = `C:\actions-runner\bin\Runner.Listener.exe`
)

// InspectHyperVImage only accepts locally provisioned Windows images. A
// missing local tag must never cause a pull of an unrelated public image.
// Create by the inspected ID so a concurrent retag cannot change the image.
func InspectHyperVImage(ctx context.Context, client DockerAPI, image string) (string, error) {
	result, err := client.ImageInspect(ctx, image)
	if err != nil {
		return "", fmt.Errorf("inspect local Windows runner image %q (build or pull it first): %w", image, err)
	}
	if result.ID == "" || result.Os != "windows" || result.Architecture != "amd64" {
		return "", fmt.Errorf("local runner image %q must be windows/amd64", image)
	}
	if result.Config == nil || len(result.Config.Volumes) != 0 {
		return "", errors.New("expected a Windows runner image with a configuration and no volumes")
	}
	return result.ID, nil
}

func (p *DockerProvider) startHyperVInstance(ctx context.Context, name, jit string) (id string, err error) {
	if jit == "" {
		return "", errors.New("missing JIT config for Hyper-V runner")
	}
	// Docker errors can echo the supplied environment. Never send JIT
	// credentials to the manager log, even for a rejected create request.
	defer func() {
		if err != nil && strings.Contains(err.Error(), jit) {
			err = errors.New(strings.ReplaceAll(err.Error(), jit, "[REDACTED]"))
		}
	}()
	imageID, err := InspectHyperVImage(ctx, p.dockerClient, p.runnerImage)
	if err != nil {
		return "", err
	}
	created, err := p.dockerClient.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{
		Name:     name,
		Platform: p.platform,
		Config: &container.Config{
			Image:      imageID,
			User:       windowsRunnerUser,
			Entrypoint: []string{windowsListener},
			Cmd:        []string{"run"},
			Env:        p.buildContainerEnv(jit),
			Labels:     map[string]string{ManagedByLabel: ManagedByValue, hyperVRunnerLabel: "true"},
		},
		HostConfig: &container.HostConfig{
			Isolation:   container.IsolationHyperV,
			NetworkMode: container.NetworkMode(p.network),
			Resources:   container.Resources{Memory: p.memoryBytes, CPUCount: int64(p.dockerConfig.CPU)},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create Hyper-V runner: %w", err)
	}
	if created.ID == "" {
		return "", errors.New("received an empty Hyper-V runner ID from Docker")
	}
	if err := p.verifyAndStartHyperV(ctx, created.ID); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return "", errors.Join(err, removeHyperVRunner(cleanupCtx, p.dockerClient, created.ID))
	}
	return created.ID, nil
}

// Never start a runner on a daemon that ignored or downgraded the requested
// isolation. Inspect before start, while no code in the image has run.
func (p *DockerProvider) verifyAndStartHyperV(ctx context.Context, id string) error {
	result, err := p.dockerClient.ContainerInspect(ctx, id, dockerclient.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("verify Hyper-V isolation before start: %w", err)
	}
	c := result.Container
	host := c.HostConfig
	if c.ID != id || host == nil || host.Isolation != container.IsolationHyperV {
		return errors.New("refusing to start runner without confirmed Hyper-V isolation")
	}
	if c.Config == nil || c.Config.User != windowsRunnerUser || host.Privileged ||
		len(host.Mounts)+len(host.Binds)+len(host.VolumesFrom)+len(c.Mounts)+len(c.Config.Volumes) != 0 {
		return errors.New("Hyper-V runner must use ContainerUser without privileges or mounts")
	}
	if _, err := p.dockerClient.ContainerStart(ctx, id, dockerclient.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start Hyper-V runner: %w", err)
	}
	return nil
}

// Windows runners have no daemon access or child resources to discover.
func removeHyperVRunner(ctx context.Context, client RunnerCleanupAPI, id string) error {
	if id == "" {
		return errors.New("empty Hyper-V runner ID")
	}
	_, err := client.ContainerRemove(ctx, id, dockerclient.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove Hyper-V runner %s: %w", id, err)
	}
	return nil
}

// ReconcileHyperVRunners runs under the manager lock. There are no legacy
// Windows runners, so never adopt a container by name or generic label alone.
func ReconcileHyperVRunners(ctx context.Context, client RunnerCleanupAPI) error {
	result, err := client.ContainerList(ctx, dockerclient.ContainerListOptions{All: true, Filters: make(dockerclient.Filters).Add("label", hyperVRunnerLabel+"=true")})
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range result.Items {
		if c.Labels[hyperVRunnerLabel] == "true" && c.Labels[ManagedByLabel] == ManagedByValue {
			if err := removeHyperVRunner(ctx, client, c.ID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
