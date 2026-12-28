package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	dockerclient "github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/jsonmessage"
	"github.com/moby/moby/client/pkg/versions"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/ysya/runscaler/internal/config"
	"github.com/ysya/runscaler/internal/provider"
)

const minDockerAPIVersion = "1.49"

func requireDockerAPIVersion(serverVersion, clientVersion string) error {
	if serverVersion == "" {
		return fmt.Errorf("docker daemon did not report an API version; Docker Engine 28.1 or newer (API %s+) is required", minDockerAPIVersion)
	}
	if versions.LessThan(serverVersion, minDockerAPIVersion) {
		return fmt.Errorf("docker daemon API version %s is too old; Docker Engine 28.1 or newer (API %s+) is required", serverVersion, minDockerAPIVersion)
	}
	if clientVersion == "" || versions.LessThan(clientVersion, minDockerAPIVersion) {
		return fmt.Errorf("docker client is using API version %q; API %s+ is required (check DOCKER_API_VERSION)", clientVersion, minDockerAPIVersion)
	}
	return nil
}

func runOptionalImagePreflight(cmd *cobra.Command, scaleSets []config.ScaleSetConfig, pullDocker, ensureTart func(context.Context, config.ScaleSetConfig) error) error {
	preflight, err := cmd.Flags().GetBool("preflight")
	if err != nil && cmd.Flags().Lookup("preflight") != nil {
		return err
	}
	if !preflight {
		return nil
	}
	fmt.Fprintln(cmd.OutOrStdout(), "\nPreparing runner images (downloads may take a while)...")
	if err := prepareRunnerImages(commandContext(cmd), scaleSets, pullDocker, ensureTart); err != nil {
		return fmt.Errorf("image preflight failed: %w", err)
	}
	return nil
}

// prepareRunnerImages visits each image once per Docker socket and platform,
// or once per Tart host. Both startup and explicit validation preflight use it.
func prepareRunnerImages(ctx context.Context, scaleSets []config.ScaleSetConfig, pullDocker, ensureTart func(context.Context, config.ScaleSetConfig) error) error {
	type dockerImage struct{ socket, image, platform string }
	dockerDone := make(map[dockerImage]bool)
	for _, ss := range scaleSets {
		if ss.IsTart() {
			continue
		}
		images := []string{ss.RunnerImage}
		if ss.DockerDaemonMode() == "dind" {
			images = append(images, ss.Docker.EffectiveDinDImage())
		}
		for _, image := range images {
			key := dockerImage{ss.Docker.Socket, image, ss.Docker.Platform}
			if dockerDone[key] {
				continue
			}
			target := ss
			target.RunnerImage = image
			if err := pullDocker(ctx, target); err != nil {
				return err
			}
			dockerDone[key] = true
		}
	}
	type tartImage struct{ home, image string }
	tartDone := make(map[tartImage]bool)
	for _, ss := range scaleSets {
		key := tartImage{ss.Tart.Home, ss.RunnerImage}
		if !ss.IsTart() || tartDone[key] {
			continue
		}
		if err := ensureTart(ctx, ss); err != nil {
			return err
		}
		tartDone[key] = true
	}
	return nil
}

func pullDockerRunnerImage(ctx context.Context, ss config.ScaleSetConfig, clients map[string]*dockerclient.Client, out io.Writer, logger *slog.Logger) error {
	if ss.Docker.Isolation == config.HyperVIsolation {
		_, err := provider.InspectHyperVImage(ctx, clients[ss.Docker.Socket], ss.RunnerImage)
		if err == nil {
			logger.Info("Using local Windows runner image", slog.String("image", ss.RunnerImage))
		}
		return err
	}
	logger.Info("Pulling runner image", slog.String("image", ss.RunnerImage), slog.String("platform", ss.Docker.Platform))
	pullCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	var platform *ocispec.Platform
	if ss.Docker.Platform != "" {
		parts := strings.SplitN(ss.Docker.Platform, "/", 3)
		platform = &ocispec.Platform{OS: parts[0], Architecture: parts[1]}
		if len(parts) == 3 {
			platform.Variant = parts[2]
		}
	}
	pull, err := provider.PullDockerImage(pullCtx, clients[ss.Docker.Socket], ss.RunnerImage, platform)
	if err != nil {
		return fmt.Errorf("failed to pull runner image %s: %w", ss.RunnerImage, err)
	}
	defer pull.Close()
	fd := os.Stdout.Fd()
	if err := jsonmessage.DisplayJSONMessagesStream(pull, out, fd, term.IsTerminal(int(fd)), nil); err != nil {
		return fmt.Errorf("failed to pull runner image %s: %w", ss.RunnerImage, err)
	}
	return nil
}

func ensureTartRunnerImage(ctx context.Context, ss config.ScaleSetConfig, logger *slog.Logger) error {
	return provider.EnsureTartImage(ctx, provider.TartCommandRunner(ss.Tart.Home), ss.RunnerImage, logger)
}
