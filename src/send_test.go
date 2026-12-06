// send_test.go

package main

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
)

func TestSendValidation(t *testing.T) {
	s := service{max: scriptedMAX(t)}
	handler := s.routes()
	for _, tc := range []struct {
		name, media, key, body string
		status                 int
		code                   string
	}{
		{"missing key", "application/json", "", `{"chat_id":"42","text":"hello"}`, 400, "invalid_request"},
		{"invalid key", "application/json", "two words", `{"chat_id":"42","text":"hello"}`, 400, "invalid_request"},
		{"wrong media", "text/plain", "key", "hello", 415, "unsupported_media_type"},
		{"missing media", "", "key", "hello", 415, "unsupported_media_type"},
		{"unknown field", "application/json", "key", `{"chat_id":"42","text":"hello","unknown":true}`, 400, "invalid_request"},
		{"blank text", "application/json", "key", `{"chat_id":"42","text":"  "}`, 400, "invalid_request"},
		{"JSON attachments", "application/json", "key", `{"chat_id":"42","text":"hello","attachments":[{"part":"file"}]}`, 400, "invalid_request"},
		{"text limit", "application/json", "key", `{"chat_id":"42","text":"` + strings.Repeat("я", 4001) + `"}`, 422, "message_unsupported"},
		{"empty row", "application/json", "key", `{"chat_id":"42","text":"hello","buttons":[[]]}`, 400, "invalid_request"},
		{"blank label", "application/json", "key", `{"chat_id":"42","text":"hello","buttons":[[{"type":"action","text":" ","payload":"go"}]]}`, 400, "invalid_request"},
		{"missing payload", "application/json", "key", `{"chat_id":"42","text":"hello","buttons":[[{"type":"action","text":"Go"}]]}`, 400, "invalid_request"},
		{"invalid link", "application/json", "key", `{"chat_id":"42","text":"hello","buttons":[[{"type":"link","text":"Go","url":"ftp://files.test"}]]}`, 400, "invalid_request"},
		{"invalid button type", "application/json", "key", `{"chat_id":"42","text":"hello","buttons":[[{"type":"unknown","text":"Go"}]]}`, 400, "invalid_request"},
		{"missing boundary", "multipart/form-data", "key", "", 400, "invalid_request"},
		{"malformed multipart", "multipart/form-data; boundary=b", "key", "--b\r\nmalformed-header\r\n", 400, "invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gatewayRequest(handler, "POST", "/v1/messages", tc.media, tc.key, tc.body)
			checkAPIResult(t, r, tc.status, tc.code, "not_sent")
		})
	}
}

func multipartMessage(t *testing.T, message, media string, names []string) (string, string) {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="message"`},
		"Content-Type":        {media},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(message)); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		part, err := w.CreateFormFile(name, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("abc")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return w.FormDataContentType(), body.String()
}

func TestMultipartSendValidation(t *testing.T) {
	const plain = `{"chat_id":"42","text":"hello"}`
	const twoFiles = `{"chat_id":"42","attachments":[{"part":"one","filename":"one.txt","content_type":"text/plain"},{"part":"two","filename":"two.png","content_type":"image/png"}]}`
	var names, files []string
	for i := range 12 {
		name := "file" + strconv.Itoa(i)
		names = append(names, name)
		files = append(files, `{"part":"`+name+`","filename":"one.png","content_type":"image/png"}`)
	}
	tooMany := `{"chat_id":"42","text":"hello","buttons":[[{"type":"action","text":"Go","payload":"go"}]],"attachments":[` + strings.Join(files, ",") + `]}`
	s := service{max: scriptedMAX(t)}
	for _, tc := range []struct {
		name, body, media string
		parts             []string
		status            int
		code              string
	}{
		{"metadata media", plain, "text/plain", nil, 400, "invalid_request"},
		{"invalid metadata", "[]", "application/json", nil, 400, "invalid_request"},
		{"oversized metadata", strings.Repeat(" ", maxJSON+1), "application/json", nil, 413, "attachment_too_large"},
		{"duplicate part", plain, "application/json", []string{"one", "one"}, 400, "invalid_request"},
		{"unlisted part", plain, "application/json", []string{"one"}, 400, "invalid_request"},
		{"missing part", twoFiles, "application/json", []string{"one"}, 400, "invalid_request"},
		{"incorrect size", `{"chat_id":"42","attachments":[{"part":"one","filename":"one.txt","content_type":"text/plain","size_bytes":4}]}`, "application/json", []string{"one"}, 400, "invalid_request"},
		{"too many parts", plain, "application/json", append(append([]string(nil), names...), "extra"), 422, "attachment_unsupported"},
		{"keyboard and 12 files", tooMany, "application/json", names, 422, "attachment_unsupported"},
		{"generic file with another attachment", twoFiles, "application/json", []string{"one", "two"}, 422, "attachment_unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			media, body := multipartMessage(t, tc.body, tc.media, tc.parts)
			response := gatewayRequest(s.routes(), "POST", "/v1/messages", media, "valid-key", body)
			checkAPIResult(t, response, tc.status, tc.code, "not_sent")
		})
	}
}

func TestSendCachesRateLimitAndUnknownDelivery(t *testing.T) {
	const body = `{"chat_id":"42","text":"hello","reply_to":"parent","buttons":[[{"type":"action","text":"Go","payload":"go"}]]}`
	const upstreamBody = `{"text":"hello","link":{"type":"reply","mid":"parent"},"attachments":[{"type":"inline_keyboard","payload":{"buttons":[[{"type":"callback","text":"Go","payload":"go"}]]},"filename":""}]}`
	for _, tc := range []struct {
		name, raw, code, delivery, retry string
		upstream, status                 int
	}{
		{"rate limit", `{"code":"rate.limit"}`, "rate_limited", "not_sent", "60", 429, 429},
		{"upstream failure", "", "delivery_unknown", "unknown", "", 503, 504},
		{"missing message ID", `{"message":{"body":{}}}`, "delivery_unknown", "unknown", "", 200, 504},
		{"unsupported", `{"code":"message.unsupported"}`, "message_unsupported", "not_sent", "", 400, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := service{store: testStore(t), max: scriptedMAX(t, maxExchange{method: "POST", path: "/messages", query: "chat_id=42",
				request: upstreamBody, status: tc.upstream, response: tc.raw, headers: http.Header{"Retry-After": {"60"}},
			})}
			handler := s.routes()
			for range 2 {
				response := gatewayRequest(handler, "POST", "/v1/messages", "application/json", "same-key", body)
				checkAPIResult(t, response, tc.status, tc.code, tc.delivery)
				if retry := response.Header().Get("Retry-After"); retry != tc.retry {
					t.Errorf("Retry-After: got %q, want %q", retry, tc.retry)
				}
			}
		})
	}
}

func TestUploadRejectedByMAX(t *testing.T) {
	const body = `{"chat_id":"42","attachments":[{"part":"clip","filename":"clip.mp4","content_type":"video/mp4"}]}`
	for _, tc := range []struct {
		name, raw, code  string
		upstream, status int
	}{
		{"quota", `{"code":"UPLOAD.QUOTA"}`, "attachment_quota_exceeded", 429, 429},
		{"file size", "", "attachment_too_large", 413, 413},
		{"media type", "", "attachment_unsupported", 415, 422},
		{"unsafe upload URL", `{"url":"http://media.test/upload"}`, "upstream_error", 200, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := service{store: testStore(t), max: scriptedMAX(t, maxExchange{
				method: "POST", path: "/uploads", query: "type=video", status: tc.upstream, response: tc.raw,
			})}
			media, payload := multipartMessage(t, body, "application/json", []string{"clip"})
			response := gatewayRequest(s.routes(), "POST", "/v1/messages", media, "upload-key", payload)
			checkAPIResult(t, response, tc.status, tc.code, "not_sent")
			if !strings.Contains(response.Body.String(), `"attachment_index":0`) {
				t.Fatalf("missing attachment index: %s", response.Body)
			}
		})
	}
}

func TestSendUpstreamNetworkError(t *testing.T) {
	s := service{store: testStore(t), max: maxClient{base: "https://max.test", http: &http.Client{
		Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return nil, errors.New("upstream connection interrupted")
		}),
	}}}
	response := gatewayRequest(s.routes(), "POST", "/v1/messages", "application/json", "key", `{"chat_id":"42","text":"hello"}`)
	checkAPIResult(t, response, 504, "delivery_unknown", "unknown")
}

func TestSendStoreUnavailable(t *testing.T) {
	s := service{store: testStore(t), max: scriptedMAX(t)}
	if err := s.store.Close(); err != nil {
		t.Fatal(err)
	}
	response := gatewayRequest(s.routes(), "POST", "/v1/messages", "application/json", "open-key", `{"chat_id":"42","text":"hello"}`)
	checkAPIResult(t, response, 500, "internal_error", "unknown")
}
