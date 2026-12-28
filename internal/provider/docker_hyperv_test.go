package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	dockerclient "github.com/moby/moby/client"

	"github.com/ysya/runscaler/internal/config"
)

func hyperVScaleSet() config.ScaleSetConfig {
	return config.ScaleSetConfig{
		Provider:    config.DefaultProvider,
		RunnerImage: "runscaler-windows:local",
		Docker: config.DockerConfig{
			Platform: config.WindowsPlatform, Isolation: config.HyperVIsolation, DaemonMode: "none",
			CPU: 2, Memory: 4096, Env: []string{"TEST_VAR=ok"},
		},
	}
}

type hyperVTransport func(*http.Request) (*http.Response, error)

func (f hyperVTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Exercise actual Moby request encoding and inspect decoding without relying
// on a Windows daemon or creating GitHub registrations in CI.
func TestHyperVRunnerLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, isolation string
	}{
		{"success", "hyperv"}, {"rejected create", "hyperv"}, {"process", "process"}, {"default", "default"}, {"empty", ""},
		{"missing host config", ""}, {"inspect failure", ""}, {"unexpected mount", "hyperv"},
		{"wrong user", "hyperv"}, {"start failure", "hyperv"}, {"cancel during inspect", "hyperv"},
		{"missing image", ""}, {"linux image", ""}, {"image volume", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls []string
			const jit = "synthetic-jit-value"
			transport := hyperVTransport(func(r *http.Request) (*http.Response, error) {
				h := make(http.Header)
				h.Set("Content-Type", "application/json")
				code, body := 200, ""
				switch {
				case r.URL.Path == "/_ping":
					h.Set("API-Version", "1.49")
					body = "OK"
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/images/runscaler-windows:local/json"):
					calls = append(calls, "image")
					body = `{"Id":"image-id","Os":"windows","Architecture":"amd64","Config":{}}`
					switch tc.name {
					case "missing image":
						code, body = 404, `{"message":"missing image"}`
					case "linux image":
						body = strings.Replace(body, "windows", "linux", 1)
					case "image volume":
						body = strings.Replace(body, "{}", `{"Volumes":{"volume":{}}}`, 1)
					}
				case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/containers/create"):
					calls = append(calls, "create")
					var req struct {
						container.Config
						HostConfig container.HostConfig
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						return nil, err
					}
					host := req.HostConfig
					if r.URL.Query().Get("platform") != "windows/amd64" || req.Image != "image-id" || req.User != "ContainerUser" || !slices.Equal([]string(req.Entrypoint), []string{windowsListener}) || !slices.Equal([]string(req.Cmd), []string{"run"}) {
						t.Error("unexpected platform, image, user or command")
					}
					if !slices.Equal(req.Env, []string{"TEST_VAR=ok", "ACTIONS_RUNNER_INPUT_JITCONFIG=" + jit}) || req.Labels[hyperVRunnerLabel] != "true" || req.Labels[ManagedByLabel] != ManagedByValue {
						t.Error("unexpected runner environment or labels")
					}
					if host.Isolation != "hyperv" || len(host.Mounts)+len(host.Binds)+len(host.GroupAdd)+len(host.SecurityOpt) != 0 || host.Privileged || host.CPUCount != 2 || host.Memory != 4096<<20 || host.PidsLimit != nil || host.NanoCPUs != 0 {
						t.Error("unexpected Hyper-V host configuration")
					}
					code, body = 201, `{"Id":"fixture"}`
					if tc.name == "rejected create" {
						code, body = 400, fmt.Sprintf(`{"message":"rejected environment %s"}`, jit)
					}
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/containers/fixture/json"):
					calls = append(calls, "inspect")
					body = fmt.Sprintf(`{"Id":"fixture","HostConfig":{"Isolation":%q},"Config":{"User":"ContainerUser"}}`, tc.isolation)
					switch tc.name {
					case "missing host config":
						body = `{"Id":"fixture"}`
					case "inspect failure":
						code, body = 500, `{"message":"inspect failed"}`
					case "unexpected mount":
						body = strings.Replace(body, `"Config"`, `"Mounts":[{}],"Config"`, 1)
					case "wrong user":
						body = strings.Replace(body, "ContainerUser", "ContainerAdministrator", 1)
					case "cancel during inspect":
						cancel()
						return nil, context.Canceled
					}
				case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/containers/fixture/start"):
					calls = append(calls, "start")
					code = 204
					if tc.name == "start failure" {
						code, body = 500, `{"message":"start failed"}`
					}
				case r.Method == "DELETE" && strings.HasSuffix(r.URL.Path, "/containers/fixture"):
					calls = append(calls, "remove")
					if r.Context().Err() != nil || r.URL.Query().Get("force") != "1" || r.URL.Query().Get("v") != "1" {
						t.Error("removal must use a live context and reclaim anonymous volumes")
					}
					code = 204
				default:
					return nil, fmt.Errorf("unexpected Docker request %s %s", r.Method, r.URL.Path)
				}
				return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			client, err := dockerclient.New(dockerclient.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			p := NewDockerProvider(hyperVScaleSet(), client, slog.Default())
			id, err := p.StartInstance(ctx, "runner-deadbeef", jit)
			want := []string{"image", "create", "inspect", "remove"}
			if tc.name == "success" {
				if err != nil || id != "fixture" {
					t.Fatalf("start = %q, %v", id, err)
				}
				if err := p.RemoveInstance(ctx, id); err != nil {
					t.Fatal(err)
				}
			} else if err == nil || id != "" || strings.Contains(err.Error(), jit) {
				t.Fatal("unsafe or failed runner was accepted or leaked JIT config")
			}
			switch tc.name {
			case "rejected create":
				want = []string{"image", "create"}
			case "start failure", "success":
				want = []string{"image", "create", "inspect", "start", "remove"}
			case "missing image", "linux image", "image volume":
				want = []string{"image"}
			}
			if !slices.Equal(calls, want) {
				t.Fatalf("calls = %v, want %v (start error %v)", calls, want, err)
			}
		})
	}
}

func TestHyperVNeverFallsBack(t *testing.T) {
	for _, mode := range []string{"host", "dind", "none"} {
		ss := hyperVScaleSet()
		ss.Docker.DaemonMode = mode
		if mode == "none" {
			ss.Docker.Isolation = ""
		}
		p := NewDockerProvider(ss, nil, slog.Default())
		if _, err := p.StartInstance(t.Context(), "runner-deadbeef", "synthetic-jit"); err == nil {
			t.Fatal("accepted unsafe configuration")
		}
	}
}

func TestHyperVReconciliationRequiresBothLabels(t *testing.T) {
	md := &mockDocker{containers: []container.Summary{
		{ID: "legacy", Names: []string{"/runner-deadbeef"}},
		{ID: "generic", Labels: map[string]string{ManagedByLabel: ManagedByValue}},
		{ID: "partial", Labels: map[string]string{hyperVRunnerLabel: "true"}},
		{ID: "ours", Labels: map[string]string{ManagedByLabel: ManagedByValue, hyperVRunnerLabel: "true"}},
	}}
	md.removeErr = errors.New("cannot remove")
	if err := ReconcileHyperVRunners(t.Context(), md); !errors.Is(err, md.removeErr) {
		t.Fatalf("cleanup failure = %v", err)
	}
	md.removeErr = nil
	if err := ReconcileHyperVRunners(t.Context(), md); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(md.removed, []string{"ours", "ours"}) || len(md.containers) != 3 {
		t.Fatalf("unexpected removals %v", md.removed)
	}
}
