//go:build windows && windows_integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/actions/scaleset"
	dockerclient "github.com/moby/moby/client"

	"github.com/ysya/runscaler/internal/config"
	"github.com/ysya/runscaler/internal/controller"
	"github.com/ysya/runscaler/internal/metrics"
	"github.com/ysya/runscaler/internal/provider"
)

// The operator already requested a short-lived repository registration token.
// Supply that response only for the SDK's PAT exchange. The session, messages,
// JIT registrations and runner processes all use the live services.
type registrationClient struct {
	*http.Client
	endpoint string
	token    string
}

func (c registrationClient) Do(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.URL.String() == c.endpoint {
		body, err := json.Marshal(map[string]string{"token": c.token})
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusCreated,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	}
	return c.Client.Do(req)
}

func TestWindowsRegistrationTokenScope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	client := registrationClient{server.Client(), server.URL + "/repos/example/test/actions/runners/registration-token", "synthetic"}
	for _, tc := range []struct {
		method, url string
		status      int
	}{
		{http.MethodPost, client.endpoint, http.StatusCreated},
		{http.MethodGet, client.endpoint, http.StatusNotFound},
		{http.MethodPost, server.URL + "/repos/example/other/actions/runners/registration-token", http.StatusNotFound},
		{http.MethodPost, server.URL + "/actions/runner-registration", http.StatusNotFound},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status || bytes.Contains(body, []byte(client.token)) != (tc.status == http.StatusCreated) {
			t.Fatalf("unexpected registration response for %s %s", tc.method, tc.url)
		}
	}
}

// Run on a fresh GitHub-hosted Windows VM in a dedicated private repository.
// Queue two sequential jobs on runscaler-win-<host commit> after the listener
// signals readiness. Never attach to, update or sweep existing scale sets.
func TestLiveWindowsJobs(t *testing.T) {
	if os.Getenv("RUNSCALER_WINDOWS_E2E") != "1" {
		t.Skip("requires explicit opt-in and a disposable Windows host")
	}
	repo, sha := os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_SHA")
	token := os.Getenv("RUNSCALER_REGISTRATION_TOKEN")
	if os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("GITHUB_EVENT_NAME") != "push" ||
		!regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`).MatchString(repo) ||
		!regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(sha) || os.Getenv("RUNNER_TEMP") == "" || token == "" {
		t.Fatal("expected a hosted push with a repository runner registration token")
	}
	var event struct {
		Repository struct {
			Private  bool   `json:"private"`
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	data, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH"))
	if err != nil || json.Unmarshal(data, &event) != nil || !event.Repository.Private || event.Repository.FullName != repo {
		t.Fatal("the job fixture requires a private repository")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	logger := slog.New(slog.DiscardHandler)
	ss := config.ScaleSetConfig{
		RegistrationURL: "https://github.com/" + repo, ScaleSetName: "runscaler-win-" + sha,
		Token: "registration-already-requested", MaxRunners: 1, Provider: config.DefaultProvider,
		RunnerImage: "runscaler-windows:local",
		Docker: config.DockerConfig{
			Platform: config.WindowsPlatform, Isolation: config.HyperVIsolation, Socket: config.WindowsDockerSocket,
			DaemonMode: "none", CPU: 2, Memory: 4096,
		},
	}
	if err := ss.Validate(); err != nil {
		t.Fatal(err)
	}
	docker, err := newDockerClient(ss.Docker.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = docker.Close() }()
	ping, err := docker.Ping(ctx, dockerclient.PingOptions{NegotiateAPIVersion: true})
	if err != nil || checkDockerEngine(ping, docker.ClientVersion(), "windows") != nil {
		t.Fatal("Windows Docker engine unavailable")
	}
	if _, err := provider.InspectHyperVImage(ctx, docker, ss.RunnerImage); err != nil {
		t.Fatal(err)
	}
	client, err := ss.NewScalesetClient(logger, scaleset.WithHTTPClient(registrationClient{
		Client:   scaleset.NewHTTPClient(scaleset.HTTPClientConfig{Timeout: scaleset.MessagePollTimeout}),
		endpoint: "https://api.github.com/repos/" + repo + "/actions/runners/registration-token", token: token,
	}))
	if err != nil {
		t.Fatal(safeAPIError(err))
	}
	set, err := client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name: ss.ScaleSetName, RunnerGroupID: 1, Labels: config.BuildLabels(ss.ScaleSetName, nil),
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	})
	if err != nil {
		t.Fatalf("create disposable scale set: %v", safeAPIError(err))
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if err := client.DeleteRunnerScaleSet(cleanup, set.ID); err != nil {
			t.Errorf("delete test scale set: %v", safeAPIError(err))
			return
		}
		if existing, err := client.GetRunnerScaleSet(cleanup, 1, ss.ScaleSetName); err != nil || existing != nil {
			t.Error("could not verify test scale set removal")
		}
	}()
	client.SetSystemInfo(config.NewSystemInfo(set.ID, version))
	p := provider.NewDockerProvider(ss, docker, logger)
	s := controller.NewScaleSetController(set.ID, 0, 1, p, client, logger)
	defer s.Shutdown(context.Background())
	recorder := &metrics.Recorder{}
	done := make(chan struct{})
	var listenErr error
	go func() {
		defer close(done)
		listenErr = listenOnce(ctx, client, set.ID, ss.ScaleSetName, 1, s, recorder, logger, func() {
			if err := os.WriteFile(filepath.Join(os.Getenv("RUNNER_TEMP"), "runscaler.ready"), []byte(ss.ScaleSetName), 0600); err != nil {
				t.Error("could not signal listener readiness")
				cancel()
			}
		})
	}()
	defer func() {
		cancel()
		<-done
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-done:
			if listenErr == nil {
				t.Fatal("listener stopped before both jobs completed")
			}
			t.Fatalf("listener stopped before both jobs completed: %v", safeAPIError(listenErr))
		case <-ctx.Done():
			stats := recorder.Snapshot()
			t.Fatalf("timed out with %d starts and %d completions", stats.JobsStarted, stats.JobsCompleted)
		case <-tick.C:
			stats := recorder.Snapshot()
			status := s.RuntimeStatus()
			if status.StartFailures != 0 || status.StartAttempts > 2 {
				t.Fatalf("unexpected provisioning attempts: %d, failures: %d (%s)", status.StartAttempts, status.StartFailures, status.FailureReason)
			}
			if stats.JobsStarted > 2 || stats.JobsCompleted > 2 {
				t.Fatal("unexpected extra jobs on the disposable scale set")
			}
			starting, idle, busy, removing := s.InstanceLifecycleCounts()
			if status.StartAttempts != 2 || stats.JobsStarted != 2 || stats.JobsCompleted != 2 || starting+idle+busy+removing != 0 {
				continue
			}
			containers, err := docker.ContainerList(ctx, dockerclient.ContainerListOptions{
				All: true, Filters: make(dockerclient.Filters).Add("label", "runscaler.windows-hyperv=true"),
			})
			if err != nil || len(containers.Items) != 0 {
				t.Fatal("could not verify removal of all Hyper-V runner containers")
			}
			t.Log("Two jobs started and completed with no runner containers remaining")
			return
		}
	}
}
