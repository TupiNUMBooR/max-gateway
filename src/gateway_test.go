// gateway_test.go
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"strings"
	"testing"
)

func TestSendIdempotency(t *testing.T) {
	sends := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends++
		if r.URL.Path != "/messages" || r.URL.Query().Get("chat_id") != "-42" || r.Header.Get("Authorization") != "test-token" {
			t.Error("unexpected MAX request")
		}
		io.WriteString(w, `{"message":{"body":{"mid":"max-id"}}}`)
	}))
	defer upstream.Close()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	store, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &service{store: store, max: maxClient{base: upstream.URL, token: "test-token", http: upstream.Client()}}
	send := func(key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		return w
	}
	first := send("key", `{"chat_id":"-42","text":"hello"}`)
	if first.Code != 201 || first.Body.String() != `{"message_ids":["max-id"]}` {
		t.Fatalf("first send: %d %s", first.Code, first.Body)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	s.store, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	replay := send("key", `{"text":"hello","chat_id":"-42"}`)
	conflict := send("key", `{"chat_id":"-42","text":"changed"}`)
	if replay.Code != 201 || replay.Body.String() != first.Body.String() || conflict.Code != 409 || sends != 1 {
		t.Fatalf("replay %d, conflict %d, upstream requests %d", replay.Code, conflict.Code, sends)
	}
}

func TestCallbacksKeepOrderAndRetry(t *testing.T) {
	ctx := context.Background()
	store, err := openStore(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var seen []event
	var bodies []string
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var ev event
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Error(err)
		}
		seen = append(seen, ev)
		bodies = append(bodies, string(data))
		if len(seen) == 1 {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(204)
		}
	}))
	defer callback.Close()
	s := &service{store: store, gatewayID: "max-main", callback: callback.URL, max: maxClient{http: callback.Client()}}
	var updates []queuedUpdate
	for _, item := range []struct{ chat, id string }{{"1", "a"}, {"1", "b"}, {"2", "c"}} {
		raw := []byte(`{"update_type":"message_created","message":{"recipient":{"chat_id":` + item.chat + `},"body":{"mid":"` + item.id + `","text":"hello"}}}`)
		var u maxUpdate
		if err = json.Unmarshal(raw, &u); err != nil {
			t.Fatal(err)
		}
		ev, ok := normalize(s.gatewayID, u)
		if !ok {
			t.Fatal("could not normalize message")
		}
		updates = append(updates, queuedUpdate{event: ev, raw: raw})
	}
	if err = store.ingest(ctx, "123", updates); err != nil {
		t.Fatal(err)
	}
	if err = store.ingest(ctx, "123", updates); err != nil {
		t.Fatal(err)
	}
	if marker, err := store.marker(ctx); err != nil || marker != "123" {
		t.Fatalf("marker %q: %v", marker, err)
	}
	for _, chat := range []string{"1", "1", "2"} {
		if err = s.deliverOnce(ctx, chat); err != nil {
			t.Fatal(err)
		}
	}
	got := seen[0].MessageID + seen[1].MessageID + seen[2].MessageID + seen[3].MessageID
	if got != "aabc" || bodies[0] != bodies[1] {
		t.Fatalf("unexpected callback sequence %s", got)
	}
}

func TestMultipartSendAndIncomingFile(t *testing.T) {
	firstText := strings.Repeat("я", maxSendTextRunes)
	const lastText = "Конец"
	var upstream *httptest.Server
	upstream = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/uploads":
			if r.URL.Query().Get("type") != "image" {
				t.Error("expected image upload")
			}
			json.NewEncoder(w).Encode(map[string]string{"url": upstream.URL + "/upload"})
		case "/upload":
			file, _, err := r.FormFile("data")
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer file.Close()
			raw, _ := io.ReadAll(file)
			if string(raw) != "image body" {
				t.Error("incorrect upload bytes")
			}
			io.WriteString(w, `{"photos":{"photo":{"token":"image-token"}}}`)
		case "/messages":
			var sent struct {
				Text        string
				Attachments []maxAttachment
			}
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if sent.Text == lastText {
				if len(sent.Attachments) != 0 {
					t.Error("file repeated in the last part")
				}
				io.WriteString(w, `{"message":{"body":{"mid":"last"}}}`)
				return
			}
			if (sent.Text != "" && sent.Text != firstText) || len(sent.Attachments) != 1 || !bytes.Contains(sent.Attachments[0].Payload, []byte(`"token":"image-token"`)) {
				t.Error("file missing from the first part, or unexpected text")
			}
			io.WriteString(w, `{"message":{"body":{"mid":"photo"}}}`)
		case "/download":
			if r.Header.Get("Authorization") != "" {
				t.Error("bot token forwarded to download")
			}
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, "download body")
		default:
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	store, err := openStore(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &service{store: store, max: maxClient{base: upstream.URL, token: "test-token", http: upstream.Client()}}
	for _, tc := range []struct{ key, text, want string }{
		{"with-image", "", `{"message_ids":["photo"]}`},
		{"with-image-and-long-text", firstText + lastText, `{"message_ids":["photo","last"]}`},
	} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", `form-data; name="message"`)
		header.Set("Content-Type", "application/json")
		p, err := writer.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		message := sendRequest{ChatID: "42", Text: tc.text, Attachments: []filePart{
			{Part: "photo", Filename: "photo.png", ContentType: "image/png"},
		}}
		if err := json.NewEncoder(p).Encode(message); err != nil {
			t.Fatal(err)
		}
		p, err = writer.CreateFormFile("photo", "photo.png")
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(p, "image body")
		if err = writer.Close(); err != nil {
			t.Fatal(err)
		}
		result := gatewayRequest(s.routes(), "POST", "/v1/messages", writer.FormDataContentType(), tc.key, body.String())
		if result.Code != 201 || result.Body.String() != tc.want {
			t.Fatalf("upload: %d %s", result.Code, result.Body)
		}
	}
	data, media, err := s.prepareEvent(context.Background(), event{Type: "message_received", EventID: "incoming"}, []maxAttachment{attachment("image", map[string]string{"url": upstream.URL + "/download"})})
	if err != nil || !strings.HasPrefix(media, "multipart/form-data;") || !bytes.Contains(data, []byte("download body")) {
		t.Fatalf("unexpected attachment callback: media=%q err=%v", media, err)
	}
}

func TestInterruptedSendBecomesUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	store, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	fresh, _, _, _, err := store.reserve(context.Background(), "interrupted", "digest")
	if err != nil || !fresh {
		t.Fatalf("reservation: %v", err)
	}
	fresh, _, _, _, err = store.reserve(context.Background(), "partial", "digest")
	if err != nil || !fresh {
		t.Fatalf("partial reservation: %v", err)
	}
	progress := unconfirmedDelivery("Message delivery could not be confirmed", []string{"first"})
	if _, err = store.Exec("UPDATE sends_to_max SET body=? WHERE key='partial'", progress.bytes()); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	fresh, _, status, body, err := store.reserve(context.Background(), "interrupted", "digest")
	if err != nil || fresh || status != 504 || !bytes.Contains(body, []byte(`"delivery":"unknown"`)) {
		t.Fatalf("unexpected result after restart: %d %s (%v)", status, body, err)
	}
	fresh, _, status, body, err = store.reserve(context.Background(), "partial", "digest")
	if err != nil || fresh || status != 504 || !bytes.Equal(body, progress.bytes()) {
		t.Fatalf("confirmed prefix missing after restart: %d %s (%v)", status, body, err)
	}
}
