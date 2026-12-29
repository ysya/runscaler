package config

import (
	"strings"
	"testing"
)

func TestHyperVValidation(t *testing.T) {
	base := validScaleSetConfig()
	base.RunnerImage = "runscaler-windows:local"
	base.Docker = DockerConfig{Socket: WindowsDockerSocket, Platform: WindowsPlatform, Isolation: HyperVIsolation, DaemonMode: "none"}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := base.ValidateHost("windows", "amd64"); err != nil {
		t.Fatal(err)
	}
	if base.ValidateHost("windows", "arm64") == nil || base.ValidateHost("linux", "amd64") == nil || base.ValidateHost("darwin", "arm64") == nil {
		t.Fatal("accepted unsupported manager platform")
	}
	regular := validScaleSetConfig()
	if regular.ValidateHost("windows", "amd64") == nil {
		t.Fatal("Windows manager accepted Linux defaults")
	}
	validTart(&regular)
	if regular.ValidateHost("windows", "amd64") == nil {
		t.Fatal("Windows manager accepted Tart")
	}
	yes := true
	for _, tc := range []struct {
		name string
		edit func(*DockerConfig)
	}{
		{"omitted isolation", func(d *DockerConfig) { d.Isolation = "" }},
		{"default isolation", func(d *DockerConfig) { d.Isolation = "default" }},
		{"process isolation", func(d *DockerConfig) { d.Isolation = "process" }},
		{"linux", func(d *DockerConfig) { d.Platform = "linux/amd64" }},
		{"arm64", func(d *DockerConfig) { d.Platform = "windows/arm64" }},
		{"daemon", func(d *DockerConfig) { d.DaemonMode = "host" }},
		{"sidecar", func(d *DockerConfig) { d.DaemonMode = "dind" }},
		{"legacy sharing", func(d *DockerConfig) { d.DinD = &yes }},
		{"remote Docker", func(d *DockerConfig) { d.Socket = "tcp://example.invalid:2375" }},
		{"workspace", func(d *DockerConfig) { d.WorkspaceRoot = "/tmp/runner" }},
		{"volume", func(d *DockerConfig) { d.SharedVolume = "/shared" }},
		{"pids", func(d *DockerConfig) { d.PidsLimit = 100 }},
		{"cache", func(d *DockerConfig) { d.NativeActionsCache = true }},
		{"cache URL", func(d *DockerConfig) { d.ActionsCacheURL = "https://example.invalid" }},
		{"prune", func(d *DockerConfig) { d.Prune = &yes }},
		{"buildx", func(d *DockerConfig) { d.BuildxCleanup = &yes }},
		{"host network", func(d *DockerConfig) { d.Network = "host" }},
		{"shared network", func(d *DockerConfig) { d.Network = "container:other" }},
		{"cache env", func(d *DockerConfig) { d.Env = []string{"custom_actions_results_url=sensitive"} }},
		{"reserved env", func(d *DockerConfig) { d.Env = []string{"docker_host=sensitive"} }},
		{"JIT override", func(d *DockerConfig) { d.Env = []string{"Actions_Runner_Input_JITConfig=sensitive"} }},
		{"duplicate env", func(d *DockerConfig) { d.Env = []string{"Name=one", "NAME=sensitive"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ss := base
			tc.edit(&ss.Docker)
			if err := ss.ValidateDockerIsolation(); err == nil || strings.Contains(err.Error(), "sensitive") {
				t.Errorf("unsafe validation result %v", err)
			}
		})
	}
	base.RunnerImage = DefaultRunnerImage
	if base.ValidateDockerIsolation() == nil {
		t.Fatal("accepted Linux runner image")
	}
}

func TestHyperVSettingsInherited(t *testing.T) {
	cfg := loadTOML(t, `
provider = "docker"
runner-image = "runscaler-windows:local"
[docker]
platform = "windows/amd64"
isolation = "hyperv"
daemon-mode = "none"
dind = false
socket = "npipe:////./pipe/docker_engine"
[[scaleset]]
url = "https://github.com/example"
name = "windows"
token = "env:WINDOWS_TEST_TOKEN"
[[scaleset]]
url = "https://github.com/example"
name = "wrong"
token = "env:WINDOWS_TEST_TOKEN"
[scaleset.docker]
isolation = "process"
`)
	t.Setenv("WINDOWS_TEST_TOKEN", "test")
	sets := cfg.ResolveScaleSets()
	if len(cfg.Warnings) != 0 || len(sets) != 2 || sets[0].Docker.Isolation != HyperVIsolation {
		t.Fatalf("failed to load Hyper-V settings %v", cfg.Warnings)
	}
	if err := sets[0].Validate(); err != nil {
		t.Fatal(err)
	}
	if err := sets[1].Validate(); err == nil {
		t.Fatal("per-set downgrade accepted")
	}
}

func TestWindowsConfigRejectsUnsupportedPersistenceAndCleanup(t *testing.T) {
	yes, no := true, false
	path := "runner.log"
	cfg := Config{LogFile: &path, Diagnostics: DiagnosticsConfig{Enabled: &yes}, Disk: DiskConfig{Guard: &yes}}
	cfg.ActionsCache.Enabled = true
	if got := len(cfg.windowsErrors()); got != 4 {
		t.Fatalf("got %d errors, want 4", got)
	}
	cfg = Config{Diagnostics: DiagnosticsConfig{Enabled: &no}, Disk: DiskConfig{Guard: &no}}
	if errs := cfg.windowsErrors(); len(errs) != 0 {
		t.Fatal(errs)
	}
}
