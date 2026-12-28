package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// jitConfigEnv is matched case-insensitively, as the GitHub runner reads it.
const jitConfigEnv = "ACTIONS_RUNNER_INPUT_JITCONFIG"

// managedEnv lists the other variables the Docker provider sets itself.
var managedEnv = []string{"DOCKER_HOST", "SHARED_DIR"}

// envErrors reports invalid docker.env entries. Messages never include a
// value, which may be a credential.
func (dc DockerConfig) envErrors() []error {
	var errs []error
	seen := map[string]bool{}
	for i, entry := range dc.Env {
		name, value, found := strings.Cut(entry, "=")
		// Keep the ASCII name check on the original input. Windows treats
		// environment names case-insensitively.
		if dc.Isolation == HyperVIsolation && envNameRe.MatchString(name) {
			name = strings.ToUpper(name)
		}
		switch {
		case !found || !envNameRe.MatchString(name):
			errs = append(errs, fmt.Errorf("docker.env[%d] must be NAME=value", i))
		case strings.EqualFold(name, jitConfigEnv) || slices.Contains(managedEnv, name):
			errs = append(errs, fmt.Errorf("docker.env cannot set %s, which runner manages", name))
		case dc.Isolation == HyperVIsolation && (name == "CUSTOM_ACTIONS_RESULTS_URL" || strings.HasPrefix(name, "ACTIONS_RUNNER_INPUT_")):
			errs = append(errs, fmt.Errorf("docker.env cannot set %s in a Hyper-V runner", name))
		case name == "CUSTOM_ACTIONS_RESULTS_URL" && dc.ActionsCacheURL != "":
			errs = append(errs, fmt.Errorf("docker.env cannot set %s while a local Actions cache is configured", name))
		case strings.ContainsRune(value, 0):
			errs = append(errs, fmt.Errorf("docker.env value of %s contains a NUL byte", name))
		case seen[name]:
			errs = append(errs, fmt.Errorf("docker.env sets %s more than once", name))
		}
		seen[name] = true
	}
	return errs
}
