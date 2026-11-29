// http_log_test.go
package main

import (
	"context"
	"errors"
	"net"
	"net/url"
	"syscall"
	"testing"
)

func TestHTTPOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		status     int
		err        error
	}{
		{"HTTP status", "HTTP 503", 503, nil},
		{"canceled", "request canceled", 0, context.Canceled},
		{"deadline", "timeout", 0, context.DeadlineExceeded},
		{"DNS", "DNS lookup failed", 0, &net.DNSError{Err: "no such host", Name: "private.test"}},
		{"connection refused", "connection refused", 0, syscall.ECONNREFUSED},
		{"connection reset", "connection reset", 0, syscall.ECONNRESET},
		{"oversized response", "HTTP 200 (response too large)", 200, errLimit},
		{"other network failure", "network or protocol error", 0, errors.New("private detail")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.err
			if err != nil {
				err = &url.Error{Op: "Post", URL: "https://example.com?token=secret", Err: err}
			}
			if got := httpOutcome(tc.status, err); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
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
