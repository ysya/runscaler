package config

import (
	"errors"
	"strings"
)

const (
	HyperVIsolation     = "hyperv"
	WindowsPlatform     = "windows/amd64"
	WindowsDockerSocket = "npipe:////./pipe/docker_engine"
)

// ValidateDockerIsolation is also checked by the provider before it selects
// a start path. A Windows platform can never fall back to a Linux runner.
func (ss *ScaleSetConfig) ValidateDockerIsolation() error {
	dc := ss.Docker
	osName, _, _ := strings.Cut(dc.Platform, "/")
	if dc.Isolation == "" && !strings.EqualFold(osName, "windows") {
		return nil
	}
	switch {
	case dc.Isolation != HyperVIsolation || dc.Platform != WindowsPlatform:
		return errors.New("set docker.platform = windows/amd64 and docker.isolation = hyperv together for Windows runners")
	case ss.RunnerImage == "" || ss.RunnerImage == DefaultRunnerImage:
		return errors.New("Hyper-V requires a locally built Windows runner-image")
	case ss.DockerDaemonMode() != "none" || (dc.DinD != nil && *dc.DinD):
		return errors.New("Hyper-V requires docker.daemon-mode = none and cannot share a Docker daemon")
	case dc.Socket != "" && dc.Socket != WindowsDockerSocket:
		return errors.New("Hyper-V requires the local Docker engine named pipe")
	case dc.WorkspaceRoot != "" || dc.SharedVolume != "" || dc.SharedVolumeName != "":
		return errors.New("Hyper-V does not support docker.workspace-root or shared volumes")
	case dc.PidsLimit != 0:
		return errors.New("Hyper-V does not support docker.pids-limit")
	case dc.ActionsCacheURL != "" || dc.NativeActionsCache:
		return errors.New("Hyper-V does not support custom Actions cache receivers")
	case ss.IsDockerPruneEnabled() || ss.IsBuildxCleanupEnabled():
		return errors.New("Hyper-V does not support daemon-wide prune or buildx cleanup")
	case strings.EqualFold(dc.Network, "host") || strings.HasPrefix(strings.ToLower(dc.Network), "container:"):
		return errors.New("Hyper-V requires a private network namespace")
	}
	return errors.Join(dc.envErrors()...)
}

// ValidateHost checks the actual manager before any Docker or GitHub calls.
func (ss *ScaleSetConfig) ValidateHost(goos, arch string) error {
	if goos == "windows" {
		if arch != "amd64" || ss.Provider != DefaultProvider || ss.Docker.Isolation != HyperVIsolation || ss.Docker.Platform != WindowsPlatform {
			return errors.New("the Windows preview requires an x64 host, provider docker, docker.platform = windows/amd64 and docker.isolation = hyperv")
		}
	} else if !ss.IsTart() && ss.Docker.Isolation == HyperVIsolation {
		return errors.New("Hyper-V isolation requires a Windows x64 host")
	}
	return nil
}

func (c *Config) windowsErrors() []error {
	var errs []error
	if c.LogFile != nil && *c.LogFile != "" {
		errs = append(errs, errors.New("the Windows preview supports console logging only"))
	}
	if (c.Diagnostics.Enabled != nil && *c.Diagnostics.Enabled) || c.Diagnostics.CaptureLogs {
		errs = append(errs, errors.New("the Windows preview does not support file diagnostics"))
	}
	if c.ActionsCache.Enabled {
		errs = append(errs, errors.New("the Windows preview does not support the local Actions cache"))
	}
	if c.Disk.Guard != nil && *c.Disk.Guard {
		errs = append(errs, errors.New("the Windows preview does not support daemon-wide disk reclamation"))
	}
	return errs
}
