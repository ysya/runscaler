package main

import (
	"io"
	"path/filepath"
	"runtime"
	"testing"

	dockerclient "github.com/moby/moby/client"
	"github.com/spf13/viper"

	"github.com/ysya/runscaler/internal/config"
)

func TestWindowsDockerEngine(t *testing.T) {
	for _, tc := range []struct {
		host, daemon, api string
		ok                bool
	}{
		{"windows", "windows", "1.49", true},
		{"windows", "windows", "1.48", false},
		{"windows", "linux", "1.49", false},
		{"windows", "", "1.49", false},
		{"darwin", "windows", "1.49", false},
		{"linux", "linux", "1.49", true},
		{"darwin", "", "1.49", true},
	} {
		ping := dockerclient.PingResult{APIVersion: tc.api, OSType: tc.daemon}
		if err := checkDockerEngine(ping, "1.49", tc.host); (err == nil) != tc.ok {
			t.Errorf("%+v produced %v", tc, err)
		}
	}
}

func TestWindowsExampleConfiguration(t *testing.T) {
	t.Setenv("RUNNER_TOKEN", "test-token")
	v := viper.New()
	v.SetConfigFile(filepath.Join("..", "..", "images", "actions-runner-windows", "config.example.toml"))
	v.SetDefault("log-level", config.DefaultLogLevel)
	v.SetDefault("log-format", config.DefaultLogFormat)
	if runtime.GOOS != "windows" {
		v.SetDefault("docker.socket", config.WindowsDockerSocket)
		v.SetDefault("docker.dind", false)
	}
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(v)
	if err != nil {
		t.Fatal(err)
	}
	sets := cfg.ResolveScaleSets()
	if len(cfg.Warnings) > 0 || len(sets) != 1 || cfg.EffectiveConcurrent(sets) != 1 {
		t.Fatalf("bad example configuration %v", cfg.Warnings)
	}
	ss := sets[0]
	if err := ss.ValidateHost("windows", "amd64"); err != nil {
		t.Fatal(err)
	}
	if err := ss.Validate(); err != nil {
		t.Fatal(err)
	}
	if ss.Docker.Socket != config.WindowsDockerSocket || ss.DockerDaemonMode() != "none" || ss.Token != "test-token" {
		t.Fatal("unexpected Docker or credential settings")
	}
	_, err = validateLocalConfig(cfg, io.Discard)
	if runtime.GOOS == "windows" {
		if err != nil || cfg.Diagnostics.IsEnabled() || cfg.IsDiskGuardEnabled() {
			t.Fatalf("unsafe Windows defaults or invalid config: %v", err)
		}
		t.Setenv("DOCKER_HOST", "tcp://example.invalid:2375")
		client, err := newDockerClient(ss.Docker.Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = client.Close() }()
		if client.DaemonHost() != config.WindowsDockerSocket {
			t.Fatal("Docker client redirected away from the local named pipe")
		}
	} else if err == nil {
		t.Fatal("Windows configuration accepted on a Unix host")
	}
}
