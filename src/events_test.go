// events_test.go

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T) *storage {
	t.Helper()
	store, err := openStore(filepath.Join(t.TempDir(), "gateway.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestPollAndDeliverUpdates(t *testing.T) {
	const query = "limit=100&timeout=60&types=message_created%2Cmessage_edited%2Cmessage_removed%2Cmessage_callback"
	const created = `{"update_type":"message_created","message":{"recipient":{"chat_id":-42,"chat_type":"chat"},"sender":{"user_id":7},"body":{"mid":"m1","text":"new"},"link":{"type":"reply","message":{"mid":"m0"}}}}`
	const edited = `{"update_type":"message_edited","timestamp":81,"message":{"recipient":{"chat_id":-42,"chat_type":"chat"},"body":{"mid":"m1"}}}`
	const removed = `{"update_type":"message_removed","chat_id":-42,"post_id":"m1"}`
	const pressed = `{"update_type":"message_callback","message":{"recipient":{"chat_id":-42,"chat_type":"channel"}},"callback":{"callback_id":"cb1","user":{"user_id":7},"payload":"go"}}`
	const skipped = `{"update_type":"message_created","message":{"recipient":{"chat_id":7,"chat_type":"dialog"},"body":{"mid":"empty","attachments":[{"type":"contact"}]}}}`
	const batch = `{"marker":9007199254740993,"updates":[` + created + "," + edited + "," + removed + "," + pressed + "," + skipped + `,17,{"update_type":"other"},{"update_type":"message_edited"},{"update_type":"message_removed"},{"update_type":"message_callback","chat_id":-42}]}`
	ctx := context.Background()
	s := service{
		store: testStore(t), gatewayID: "max-main", wake: make(chan struct{}, 1),
		max: scriptedMAX(t,
			maxExchange{method: "GET", path: "/updates", query: query, status: 200, response: batch},
			maxExchange{method: "GET", path: "/updates", query: "limit=100&marker=9007199254740993&timeout=60&types=message_created%2Cmessage_edited%2Cmessage_removed%2Cmessage_callback", status: 200, response: `{"marker":9007199254740994,"updates":[` + created + `]}`},
		),
	}
	for range 2 {
		if err := s.pollOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if marker, err := s.store.marker(ctx); marker != "9007199254740994" || err != nil || len(s.wake) != 1 {
		t.Fatalf("marker %q, wake count %d: %v", marker, len(s.wake), err)
	}

	text := "new"
	empty := ""
	payload := "go"
	emptyAttachments := []filePart{}
	want := []event{
		{Type: "message_received", GatewayID: "max-main", ChatID: "-42", ChatType: "group", UserID: "7", MessageID: "m1", Text: &text, ReplyTo: "m0"},
		{Type: "message_edited", GatewayID: "max-main", ChatID: "-42", ChatType: "group", MessageID: "m1", Text: &empty, Attachments: &emptyAttachments},
		{Type: "message_deleted", GatewayID: "max-main", ChatID: "-42", MessageID: "m1"},
		{Type: "button_pressed", GatewayID: "max-main", ChatID: "-42", ChatType: "channel", InteractionID: "cb1", UserID: "7", Payload: &payload},
	}
	seen := make(chan event, len(want)+2)
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected callback request: %s %v", r.Method, r.Header)
		}
		var got event
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		seen <- got
		w.WriteHeader(204)
	}))
	defer callback.Close()
	s.callback, s.max.http = callback.URL, callback.Client()
	for range len(want) {
		if err := s.deliverOnce(ctx, "-42"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.deliverOnce(ctx, "7"); err != nil {
		t.Fatal(err)
	}
	if err := s.deliverOnce(ctx, "-42"); !errors.Is(err, sql.ErrNoRows) || len(seen) != len(want) {
		t.Fatalf("queue not drained as expected: %v, %d callbacks", err, len(seen))
	}
	for i, expected := range want {
		got := <-seen
		identity := []string{"m1", "m1:81", "m1", "cb1"}[i]
		expected.EventID = expected.Type + ":" + digestString(identity)
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("callback %d: got %+v, want %+v", i, got, expected)
		}
	}
	var delivered, skippedCount int
	if err := s.store.QueryRow("SELECT count(*) FILTER (WHERE state='delivered'), count(*) FILTER (WHERE state='skipped') FROM callbacks_to_app").Scan(&delivered, &skippedCount); err != nil || delivered != 4 || skippedCount != 1 {
		t.Fatalf("stored callbacks: delivered=%d skipped=%d: %v", delivered, skippedCount, err)
	}
}

func TestPollFailureKeepsCursor(t *testing.T) {
	for _, tc := range []struct {
		name, response, errorText string
		status                    int
	}{
		{"MAX unavailable", "", "HTTP 503", 503},
		{"MAX rate limited", "", "HTTP 429", 429},
		{"missing updates", `{"marker":99}`, "unexpected MAX updates response", 200},
		{"empty batch", `{"marker":12,"updates":[]}`, "", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := service{store: testStore(t), wake: make(chan struct{}, 1), max: scriptedMAX(t, maxExchange{
				method: "GET", path: "/updates", query: "limit=100&marker=12&timeout=60&types=message_created%2Cmessage_edited%2Cmessage_removed%2Cmessage_callback", status: tc.status, response: tc.response,
				headers: http.Header{"Retry-After": []string{"120"}},
			})}
			if err := s.store.ingest(ctx, "12", nil); err != nil {
				t.Fatal(err)
			}
			err := s.pollOnce(ctx)
			if tc.errorText == "" {
				if err != nil || len(s.wake) != 1 {
					t.Fatalf("empty poll: %v, wake count %d", err, len(s.wake))
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.errorText) || len(s.wake) != 0 {
				t.Fatalf("failed poll: %v, wake count %d", err, len(s.wake))
			}
			if tc.status == http.StatusTooManyRequests {
				var limited *pollRateLimit
				if !errors.As(err, &limited) || limited.delay != 2*time.Minute {
					t.Fatalf("rate limit = %#v, want a two-minute delay", err)
				}
			}
			if marker, err := s.store.marker(ctx); err != nil || marker != "12" {
				t.Fatalf("cursor changed to %q: %v", marker, err)
			}
		})
	}
}

func TestCallbackRejectedOrCanceled(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		status      int
		cancel      bool
	}{
		{"permanent rejection", "rejected", 422, false},
		{"canceled retry", "pending", 503, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := service{store: testStore(t), callback: "https://app.test/events", gatewayID: "max-main"}
			calls := 0
			s.max.http = &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				defer r.Body.Close()
				if tc.cancel {
					cancel()
				}
				return &http.Response{StatusCode: tc.status, Body: http.NoBody}, nil
			})}
			_, err := s.store.Exec(`INSERT INTO callbacks_to_app(id,chat,body,content_type) VALUES('event','42','{}','application/json')`)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.deliverOnce(ctx, "42"); (tc.cancel && !errors.Is(err, context.Canceled)) || (!tc.cancel && err != nil) {
				t.Fatal(err)
			}
			var state, body string
			var finished int64
			if err := s.store.QueryRow("SELECT state,body,finished FROM callbacks_to_app").Scan(&state, &body, &finished); err != nil ||
				state != tc.state || body != "{}" || calls != 1 || (finished == 0) != tc.cancel {
				t.Fatalf("callback: state=%q body=%q finished=%d calls=%d: %v", state, body, finished, calls, err)
			}
		})
	}
}

func TestIncomingVideoLookup(t *testing.T) {
	s := service{max: scriptedMAX(t, maxExchange{method: "GET", path: "/videos/video%2Fid", status: 200,
		response: `{"urls":{"mp4_720":"https://media.test/fallback","mp4_1080":"https://media.test/best"}}`})}
	upstream := s.max.http.Transport
	s.max.http.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "max.test" {
			return upstream.RoundTrip(r)
		}
		if r.URL.String() != "https://media.test/best" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected media request %s (%v)", r.URL, r.Header)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("video"))}, nil
	})
	a := attachment("video", map[string]string{"token": "video/id", "filename": "some\\dir\\clip.mp4"})
	f, failure := s.download(context.Background(), a, 1)
	if failure != nil || f.Part != "file_2" || f.Filename != "clip.mp4" || f.ContentType != "application/octet-stream" || f.SizeBytes == nil || *f.SizeBytes != 5 || string(f.data) != "video" {
		t.Fatalf("download: %+v, %v", f, failure)
	}
}

func TestEditEventWithUnavailableMedia(t *testing.T) {
	s := service{}
	ev := event{Type: "message_edited", EventID: "edit"}
	a := attachment("image", map[string]string{"url": "http://media.test/invalid"})
	raw, media, err := s.prepareEvent(context.Background(), ev, []maxAttachment{a})
	if err != nil || media != "application/json" || strings.Contains(string(raw), "attachments") {
		t.Fatalf("edit callback: %q %s: %v", media, raw, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.prepareEvent(ctx, ev, []maxAttachment{a}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled callback preparation: %v", err)
	}
}

func TestOversizedAttachmentStillDeliversMessageEvent(t *testing.T) {
	const configuredLimit = 1 << 20
	s := service{downloadFileLimit: configuredLimit, max: maxClient{http: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(make([]byte, configuredLimit+1)))}, nil
	})}}}
	ev := event{Type: "message_received", EventID: "large"}
	a := attachment("image", map[string]string{"url": "https://media.test/large"})
	raw, media, err := s.prepareEvent(t.Context(), ev, []maxAttachment{a})
	var delivered event
	if err != nil || media != "application/json" || json.Unmarshal(raw, &delivered) != nil ||
		delivered.Attachments != nil || !reflect.DeepEqual(delivered.AttachmentErrors, []string{"too_large"}) {
		t.Fatalf("oversized file callback: %q %s: %v", media, raw, err)
	}
}

func TestDeliveryRunsChatsIndependently(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	store := testStore(t)
	_, err := store.Exec(`INSERT INTO callbacks_to_app(id,chat,body,content_type) VALUES
 ('a1','1','a1','application/json'),('a2','1','a2','application/json'),('b1','2','b1','application/json')`)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	entered := make(chan string, 3)
	release := make(chan struct{})
	s := service{store: store, callback: "https://app.test/events"}
	s.max.http = &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		id := string(body)
		entered <- id
		if id == "a1" {
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	done := make(chan struct{})
	go func() { defer close(done); s.deliver(ctx) }()
	defer func() { cancel(); <-done }()
	next := func() string {
		t.Helper()
		select {
		case id := <-entered:
			return id
		case <-ctx.Done():
			t.Fatal("callback timed out")
			return ""
		}
	}
	first, second := next(), next()
	if !(first == "a1" && second == "b1" || first == "b1" && second == "a1") {
		t.Fatalf("unexpected callbacks: %q, %q", first, second)
	}
	close(release)
	if got := next(); got != "a2" {
		t.Fatalf("expected a2 after release, got %q", got)
	}
}

func TestMediaDownloadUsesItsOwnTimeout(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		time.Sleep(25 * time.Millisecond)
		_, _ = io.WriteString(w, "image data")
	}))
	defer upstream.Close()
	client := upstream.Client()
	client.Timeout = time.Millisecond
	s := service{max: maxClient{http: client}}
	data, failure := s.download(context.Background(), attachment("image", map[string]string{"url": upstream.URL}), 0)
	if failure != nil || string(data.data) != "image data" {
		t.Fatalf("download: %q (%v)", data.data, failure)
	}
	if client.Timeout != time.Millisecond {
		t.Fatal("shared client timeout was changed")
	}
}
