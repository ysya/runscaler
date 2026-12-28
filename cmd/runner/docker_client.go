package main

import (
	"errors"
	"runtime"

	dockerclient "github.com/moby/moby/client"

	"github.com/ysya/runscaler/internal/config"
)

func newDockerClient(socket string) (*dockerclient.Client, error) {
	if runtime.GOOS == "windows" {
		// Do not let DOCKER_HOST or an inherited context redirect JIT credentials.
		if socket != config.WindowsDockerSocket {
			return nil, errors.New("only the local Docker engine named pipe is supported on Windows")
		}
		return dockerclient.New(dockerclient.WithHost(socket))
	}
	return dockerclient.New(dockerclient.FromEnv, dockerclient.WithHost("unix://"+socket))
}

// Check the active engine before the first orphan sweep. Docker Desktop can
// expose either Linux or Windows containers through the same named pipe.
func checkDockerEngine(ping dockerclient.PingResult, version, goos string) error {
	if err := requireDockerAPIVersion(ping.APIVersion, version); err != nil {
		return err
	}
	if goos == "windows" && ping.OSType != "windows" {
		return errors.New("expected a Windows Docker engine, switch Docker Desktop to Windows containers")
	}
	if goos != "windows" && ping.OSType == "windows" {
		return errors.New("a Windows Docker engine requires the Windows x64 manager")
	}
	return nil
}
