package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ysya/runscaler/internal/health"
)

type noInstances struct{}

func (noInstances) InstanceCounts() (idle, busy int) { return 0, 0 }

// healthzScaleSet reads the entry for the scale set called name from a
// serving /healthz, and returns it with the whole response body.
func healthzScaleSet(t *testing.T, address, name string) (health.ScaleSetStatus, string) {
	t.Helper()
	response, err := http.Get("http://" + address + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	var parsed health.HealthResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("decode /healthz: %v\n%s", err, body)
	}
	for _, scaleSet := range parsed.ScaleSets {
		if scaleSet.Name == name {
			return scaleSet, string(body)
		}
	}
	t.Fatalf("/healthz has no scale set %q:\n%s", name, body)
	return health.ScaleSetStatus{}, ""
}

// /healthz can be bound to every interface. The SDK's error for a listener
// that disconnects carries the tenant URL and GitHub's response body, and
// none of that may appear in what /healthz serves.
func TestHealthzShowsOnlyACategoryForADisconnectedListener(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	status := health.NewHealthServer(0, "test", logger)
	status.RegisterController("builders", noInstances{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = status.Serve(listener) }()
	t.Cleanup(func() { _ = status.Shutdown(context.Background()) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sdkError := errors.New(`failed to create message session: Post "https://pipelines.example.test/tenant-4f2a/_apis/runtime/runnerscalesets/7/sessions": unexpected status (status="503 Service Unavailable", body="<html>upstream tenant-4f2a unavailable</html>")`)
	stopped := make(chan error, 1)
	go func() {
		stopped <- keepListening(ctx, "builders", status, logger, func(onReady func()) error {
			onReady()
			return sdkError
		})
	}()

	// The first reconnect waits five seconds, so the reason stays published
	// while the test reads it.
	var entry health.ScaleSetStatus
	var body string
	deadline := time.Now().Add(5 * time.Second)
	for {
		entry, body = healthzScaleSet(t, listener.Addr().String(), "builders")
		if entry.LastError != "" && entry.LastError != "connecting" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/healthz never reported the disconnect:\n%s", body)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if entry.LastError != "listener disconnected: HTTP 503 request failed" {
		t.Errorf("last_error = %q, want %q", entry.LastError, "listener disconnected: HTTP 503 request failed")
	}
	for _, private := range []string{"tenant-4f2a", "pipelines.example.test"} {
		if strings.Contains(body, private) {
			t.Errorf("/healthz response contains %q from the SDK error:\n%s", private, body)
		}
	}
	if entry.Ready {
		t.Error("scale set is reported ready while its listener is disconnected")
	}

	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("keepListening after cancellation = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("keepListening did not stop when its context ended")
	}
}
