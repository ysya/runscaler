package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestDockerEnvErrors(t *testing.T) {
	for _, tt := range []struct {
		name     string
		env      []string
		cacheURL string
		want     string
	}{
		{name: "valid", env: []string{"HTTPS_PROXY=http://proxy:3128", "EMPTY=", "QUERY=a=b"}},
		{name: "missing separator", env: []string{"secret-value"}, want: "docker.env[0] must be NAME=value"},
		{name: "missing name", env: []string{"=secret-value"}, want: "docker.env[0] must be NAME=value"},
		{name: "invalid name", env: []string{"OK=1", "1BAD=secret-value"}, want: "docker.env[1] must be NAME=value"},
		{name: "JIT config", env: []string{"ACTIONS_RUNNER_INPUT_JITCONFIG=secret-value"}, want: "cannot set ACTIONS_RUNNER_INPUT_JITCONFIG"},
		{name: "mixed-case JIT config", env: []string{"Actions_Runner_Input_JitConfig=secret-value"}, want: "cannot set Actions_Runner_Input_JitConfig"},
		{name: "Docker host", env: []string{"DOCKER_HOST=secret-value"}, want: "cannot set DOCKER_HOST"},
		{name: "shared directory", env: []string{"SHARED_DIR=secret-value"}, want: "cannot set SHARED_DIR"},
		{name: "case variants of other names", env: []string{"docker_host=1", "shared_dir=1", "A=1", "a=2"}},
		{name: "NUL byte", env: []string{"A=secret-value\x00"}, want: "docker.env value of A contains a NUL byte"},
		{name: "duplicate", env: []string{"A=1", "A=secret-value"}, want: "sets A more than once"},
		{name: "cache endpoint", env: []string{"CUSTOM_ACTIONS_RESULTS_URL=http://cache.internal/"}},
		{name: "second cache endpoint", env: []string{"CUSTOM_ACTIONS_RESULTS_URL=secret-value"}, cacheURL: "http://cache.internal/", want: "while a local Actions cache is configured"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ss := validScaleSetConfig()
			ss.Docker.Env = tt.env
			ss.Docker.ActionsCacheURL = tt.cacheURL
			got := errors.Join(ss.ValidationErrors()...)
			if tt.want == "" {
				if got != nil {
					t.Fatalf("unexpected error: %v", got)
				}
				return
			}
			if got == nil || !strings.Contains(got.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", got, tt.want)
			}
			if strings.Contains(got.Error(), "secret-value") {
				t.Fatalf("error exposes the value: %v", got)
			}
		})
	}
}

func TestLoadDockerEnvKeepsCaseAndIsReplacedPerScaleSet(t *testing.T) {
	cfg := loadTOML(t, `
url = "https://github.com/org"
token = "ghp_test"
[docker]
env = ["Mixed_Case=Value"]
[[scaleset]]
url = "https://github.com/org"
name = "inherits"
token = "ghp_test"
[[scaleset]]
url = "https://github.com/org"
name = "overrides"
token = "ghp_test"
[scaleset.docker]
env = ["OTHER=1"]
`)
	for i, want := range [][]string{{"Mixed_Case=Value"}, {"OTHER=1"}} {
		if got := cfg.ScaleSets[i].Docker.Env; !slices.Equal(got, want) {
			t.Errorf("scaleset[%d] env = %q, want %q", i, got, want)
		}
	}
}
