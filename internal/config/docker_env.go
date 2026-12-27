package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// managedEnv lists the variables the Docker provider sets itself.
var managedEnv = []string{"ACTIONS_RUNNER_INPUT_JITCONFIG", "DOCKER_HOST", "SHARED_DIR"}

// envErrors reports invalid docker.env entries. Messages never include a
// value, which may be a credential.
func (dc DockerConfig) envErrors() []error {
	var errs []error
	seen := map[string]bool{}
	for i, entry := range dc.Env {
		name, _, found := strings.Cut(entry, "=")
		switch {
		case !found || !envNameRe.MatchString(name):
			errs = append(errs, fmt.Errorf("docker.env[%d] must be NAME=value", i))
		case slices.Contains(managedEnv, name):
			errs = append(errs, fmt.Errorf("docker.env cannot set %s, which runner manages", name))
		case name == "CUSTOM_ACTIONS_RESULTS_URL" && dc.ActionsCacheURL != "":
			errs = append(errs, fmt.Errorf("docker.env cannot set %s while a local Actions cache is configured", name))
		case seen[name]:
			errs = append(errs, fmt.Errorf("docker.env sets %s more than once", name))
		}
		seen[name] = true
	}
	return errs
}
