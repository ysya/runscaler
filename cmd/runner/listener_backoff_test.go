package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

func TestListenerBackoffDoublesAndStartsOverAfterALongConnection(t *testing.T) {
	var b listenerBackoff
	failure := errors.New("connection reset")
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute, time.Minute}
	for i, w := range want {
		if got := b.next(time.Second, failure); got != w {
			t.Errorf("reconnect %d waits %v, want %v", i+1, got, w)
		}
	}
	if got := b.next(2*time.Minute, failure); got != 5*time.Second {
		t.Errorf("after a connection that outlived the cap = %v, want a fresh 5s", got)
	}
}

func TestListenerBackoffWaitsOutRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"server's wait", fmt.Errorf("failed to get message: %w", &scaleset.RateLimitError{StatusCode: 403, Kind: scaleset.RateLimitSecondary, RetryAfter: 3 * time.Minute}), 3 * time.Minute},
		{"a minute without a usable wait", &scaleset.RateLimitError{StatusCode: 403, Kind: scaleset.RateLimitSecondary}, time.Minute},
		{"backoff when the wait is shorter", &scaleset.RateLimitError{StatusCode: 429, Kind: scaleset.RateLimitSecondary, RetryAfter: time.Second}, 5 * time.Second},
		{"capped at an hour", &scaleset.RateLimitError{StatusCode: 403, Kind: scaleset.RateLimitPrimary, RetryAfter: 3 * time.Hour}, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b listenerBackoff
			if got := b.next(time.Second, tc.err); got != tc.want {
				t.Errorf("first reconnect waits %v, want %v", got, tc.want)
			}
		})
	}
}

// /healthz can be bound to every interface, and the SDK puts the tenant URL
// and GitHub's response body in its errors, so the reason it publishes for a
// disconnected listener carries only a fixed category.
func TestListenerDisconnectReasonCarriesNoResponseText(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			"HTTP failure",
			fmt.Errorf("failed to create message session: %w", errors.New(`Post "https://pipelines.example.test/tenant-4f2a/_apis/runtime/runnerscalesets/7/sessions": unexpected status (status="503 Service Unavailable", body="<html>upstream tenant-4f2a unavailable</html>")`)),
			"listener disconnected: HTTP 503 request failed",
		},
		{
			"rate limit",
			fmt.Errorf("failed to get message: %w", &scaleset.RateLimitError{StatusCode: 429, Kind: scaleset.RateLimitSecondary, RetryAfter: 90 * time.Second}),
			"listener disconnected: HTTP 429 rate limited (secondary); retry after 1m30s",
		},
		{
			"timeout",
			fmt.Errorf(`Get "https://pipelines.example.test/tenant-4f2a/message": %w`, context.DeadlineExceeded),
			"listener disconnected: timed out: context deadline exceeded",
		},
		{
			"unrecognized failure",
			errors.New(`read tcp 10.0.0.5:52114->203.0.113.9:443: connection reset; url https://pipelines.example.test/tenant-4f2a`),
			"listener disconnected: request failed",
		},
	} {
		if got := listenerDisconnectReason(tc.err); got != tc.want {
			t.Errorf("%s: reason = %q, want %q", tc.name, got, tc.want)
		}
	}
}
