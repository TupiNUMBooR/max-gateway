// http_log_test.go
package main

import (
	"net/url"
	"syscall"
	"testing"
)

func TestHTTPOutcome(t *testing.T) {
	networkError := &url.Error{Op: "Post", URL: "https://example.com?token=secret", Err: syscall.ECONNREFUSED}
	if got := httpOutcome(0, networkError); got != "connection refused" {
		t.Fatalf("network outcome: %q", got)
	}
	if got := httpOutcome(503, nil); got != "HTTP 503" {
		t.Fatalf("HTTP outcome: %q", got)
	}
}

func TestCallbackRetryDelay(t *testing.T) {
	for attempt, want := range []int{1, 2, 4, 8, 16, 32, 60, 60, 60} {
		if got := callbackRetryDelay(attempt, ""); got != want {
			t.Errorf("attempt %d: got %d, want %d", attempt, got, want)
		}
	}
	if got := callbackRetryDelay(8, "120"); got != 120 {
		t.Errorf("Retry-After: got %d, want 120", got)
	}
}
