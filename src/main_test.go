// main_test.go

package main

import (
	"strings"
	"testing"
	"time"
)

func TestRetentionSetting(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        time.Duration
	}{
		{"default", "", 24 * time.Hour},
		{"minimum", "1h", time.Hour},
		{"custom", "36h", 36 * time.Hour},
		{"below minimum", "59m", 0},
		{"invalid", "tomorrow", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SEND_RETENTION", tc.value)
			got, err := retentionSetting("SEND_RETENTION", 24*time.Hour, time.Hour)
			if got != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("got %s, %v, want %s", got, err, tc.want)
			}
		})
	}
}

func TestDownloadLimitSetting(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int64
	}{
		{"", 20 << 20},
		{"1", 1 << 20},
		{"63", 63 << 20},
		{"0", 0},
		{"64", 0},
		{"20MB", 0},
	} {
		t.Setenv("MAX_DOWNLOAD_FILE_MIB", tc.value)
		got, err := downloadLimitSetting()
		if got != tc.want || (err != nil) != (tc.want == 0) {
			t.Errorf("setting %q: got %d, %v, want %d", tc.value, got, err, tc.want)
		}
	}
}

func TestRunRejectsInvalidConfig(t *testing.T) {
	for _, tc := range []struct{ name, key, value, errorText string }{
		{"download limit", "MAX_DOWNLOAD_FILE_MIB", "0", "MAX_DOWNLOAD_FILE_MIB"},
		{"callback retention", "CALLBACK_RETENTION", "0s", "CALLBACK_RETENTION"},
		{"send retention", "SEND_RETENTION", "23h", "SEND_RETENTION"},
		{"missing token", "MAX_BOT_TOKEN", "", "MAX_BOT_TOKEN, GATEWAY_ID and MESSENGER_CALLBACK_URL are required"},
		{"invalid callback URL", "MESSENGER_CALLBACK_URL", "ftp://app.test", "must be HTTP(S) URLs"},
		{"invalid MAX URL", "MAX_API_URL", "https://user:pass@max.test", "must be HTTP(S) URLs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MAX_DOWNLOAD_FILE_MIB", "")
			t.Setenv("CALLBACK_RETENTION", "")
			t.Setenv("SEND_RETENTION", "")
			t.Setenv("MAX_BOT_TOKEN", "test-token")
			t.Setenv("GATEWAY_ID", "test-gateway")
			t.Setenv("MESSENGER_CALLBACK_URL", "https://app.test")
			t.Setenv("MAX_API_URL", "")
			t.Setenv(tc.key, tc.value)
			if err := run(); err == nil || !strings.Contains(err.Error(), tc.errorText) {
				t.Fatalf("startup error: got %v, want %q", err, tc.errorText)
			}
		})
	}
}
