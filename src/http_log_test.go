// http_log_test.go
package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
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

func TestRequestDebugDetails(t *testing.T) {
	if os.Getenv("MAX_LOG_TEST") == "true" {
		client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			body := `{"updates":[{},{}]}`
			status := http.StatusOK
			if r.URL.Path == "/messages" {
				body = `{"code":"attachment.not.ready"}`
				status = http.StatusBadRequest
			}
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		m := maxClient{base: "https://max.test", http: client}
		m.call(context.Background(), "GET", "/updates", nil, nil)
		m.call(context.Background(), "POST", "/messages", nil, nil, 3*time.Second)
		m.request(context.Background(), "GET", "https://media.test/file", "", nil, false, 100, "MAX | media download")
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRequestDebugDetails$")
	cmd.Env = append(os.Environ(), "MAX_LOG_TEST=true", "DEBUG_LOGS=true")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child test: %v\n%s", err, output)
	}
	logs := string(output)
	for _, want := range []string{"MAX | /updates | 2 updates", "MAX | /messages | attachment.not.ready, retry in 3s", "MAX | media download | 19 bytes", "(total "} {
		if !strings.Contains(logs, want) {
			t.Errorf("missing %q in %s", want, logs)
		}
	}
	if strings.Contains(logs, "-> HTTP ") {
		t.Errorf("request details repeat HTTP status: %s", logs)
	}
}
