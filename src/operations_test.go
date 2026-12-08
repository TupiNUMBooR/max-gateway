// operations_test.go

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type maxExchange struct {
	method, path, query, request string
	status                       int
	response                     string
	headers                      http.Header
}

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func scriptedMAX(t *testing.T, exchanges ...maxExchange) maxClient {
	t.Helper()
	next := 0
	t.Cleanup(func() {
		if next != len(exchanges) {
			t.Errorf("MAX requests: got %d, want %d", next, len(exchanges))
		}
	})
	client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		if next >= len(exchanges) {
			t.Fatalf("unexpected MAX request %s %s", r.Method, r.URL)
		}
		want := exchanges[next]
		next++
		if r.Method != want.method || r.URL.EscapedPath() != want.path || r.URL.RawQuery != want.query {
			t.Errorf("MAX request %d: got %s %s, want %s %s (query %q)", next, r.Method, r.URL, want.method, want.path, want.query)
		}
		if r.Header.Get("Authorization") != "test-token" {
			t.Error("missing MAX authorization")
		}
		var body []byte
		if r.Body != nil {
			var err error
			body, err = io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		if want.request == "" {
			if len(body) != 0 {
				t.Errorf("MAX request %d: unexpected body %s", next, body)
			}
		} else {
			var gotJSON, wantJSON any
			if json.Unmarshal(body, &gotJSON) != nil || json.Unmarshal([]byte(want.request), &wantJSON) != nil || !reflect.DeepEqual(gotJSON, wantJSON) {
				t.Errorf("MAX request %d: got body %s, want %s", next, body, want.request)
			}
		}
		return &http.Response{StatusCode: want.status, Header: want.headers, Body: io.NopCloser(strings.NewReader(want.response))}, nil
	})}
	return maxClient{base: "https://max.test", token: "test-token", http: client}
}

func gatewayRequest(handler http.Handler, method, path, media, key, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if media != "" {
		request.Header.Set("Content-Type", media)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func checkAPIResult(t *testing.T, response *httptest.ResponseRecorder, status int, code, delivery string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status: got %d, want %d, body %s", response.Code, status, response.Body)
	}
	if status == 204 && response.Body.Len() != 0 {
		t.Fatalf("unexpected body: %s", response.Body)
	}
	if code != "" {
		var result apiResult
		err := json.Unmarshal(response.Body.Bytes(), &result)
		if err != nil || result.Error == nil || result.Error.Code != code || result.Error.Delivery != delivery {
			t.Fatalf("got %s, want error code %q and delivery %q", response.Body, code, delivery)
		}
	}
}

func TestChatActionsAndAnswers(t *testing.T) {
	const chat = "/v1/chats/-42/"
	const answer = "/v1/interactions/cb%2F42/answer"
	action := func(body string, status int, response string) []maxExchange {
		return []maxExchange{{method: "POST", path: "/chats/-42/actions", request: body, status: status, response: response}}
	}
	reply := func(body string, status int, response string) []maxExchange {
		return []maxExchange{{method: "POST", path: "/answers", query: "callback_id=cb%2F42", request: body, status: status, response: response}}
	}
	for _, tc := range []struct {
		name, path, media, body string
		status                  int
		code                    string
		max                     []maxExchange
	}{
		{"typing", chat + "typing", "", "", 204, "", action(`{"action":"typing_on"}`, 200, `{"success":true}`)},
		{"seen", chat + "seen", "", "", 204, "", action(`{"action":"mark_seen"}`, 204, "")},
		{"seen unsupported", chat + "seen", "", "", 501, "unsupported", action(`{"action":"mark_seen"}`, 422, "")},
		{"action body", chat + "typing", "application/json", "{}", 400, "invalid_request", nil},
		{"invalid chat", "/v1/chats/042/seen", "", "", 400, "invalid_request", nil},
		{"false success", chat + "typing", "", "", 502, "upstream_error", action(`{"action":"typing_on"}`, 200, `{"success":false}`)},
		{"empty answer", answer, "", "", 204, "", reply("{}", 204, "")},
		{"notification", answer, "application/json", `{"text":"Done"}`, 204, "", reply(`{"notification":"Done"}`, 200, `{"success":true}`)},
		{"expired", answer, "application/json", "{}", 410, "interaction_expired", reply("{}", 400, `{"code":"callback.expired"}`)},
		{"rejected", answer, "", "", 502, "upstream_error", reply("{}", 422, `{"code":"invalid"}`)},
		{"wrong media", answer, "text/plain", "{}", 415, "unsupported_media_type", nil},
		{"oversized JSON", answer, "application/json", strings.Repeat(" ", maxJSON+1), 400, "invalid_request", nil},
		{"trailing JSON", answer, "application/json", "{}{}", 400, "invalid_request", nil},
		{"null text", answer, "application/json", `{"text":null}`, 400, "invalid_request", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := service{max: scriptedMAX(t, tc.max...)}
			response := gatewayRequest(s.routes(), "POST", tc.path, tc.media, "", tc.body)
			checkAPIResult(t, response, tc.status, tc.code, "")
		})
	}
}

func TestEditAndDeleteMessage(t *testing.T) {
	const path = "/v1/chats/-42/messages/id%2F1"
	const message = `{"recipient":{"chat_id":-42},"body":{"mid":"id/1"}}`
	const withMedia = `{"recipient":{"chat_id":-42},"body":{"mid":"id/1","attachments":[{"type":"image","payload":{"token":"image-token"}},{"type":"inline_keyboard","payload":{}}]}}`
	const missing = `{"code":"message.not.found"}`
	const buttons = `{"buttons":[[{"type":"action","text":"Go","payload":"go"},{"type":"link","text":"Site","url":"https://example.test"}]]}`
	textAtLimit := `{"text":"` + strings.Repeat("я", 4000) + `"}`
	lookup := func(status int, response string) maxExchange {
		return maxExchange{method: "GET", path: "/messages/id%2F1", status: status, response: response}
	}
	change := func(method, body string, status int, response string) maxExchange {
		return maxExchange{method: method, path: "/messages", query: "message_id=id%2F1", request: body, status: status, response: response}
	}
	manyAttachments := `{"recipient":{"chat_id":-42},"body":{"mid":"id/1","attachments":[` +
		strings.TrimSuffix(strings.Repeat(`{"type":"image","payload":{"token":"image"}},`, 12), ",") + `]}}`
	for _, tc := range []struct {
		name, method, body string
		status             int
		code               string
		max                []maxExchange
	}{
		{"text only", "PATCH", `{"text":""}`, 204, "", []maxExchange{lookup(200, withMedia), change("PUT", `{"text":""}`, 204, "")}},
		{"text at limit", "PATCH", textAtLimit, 204, "", []maxExchange{lookup(200, message), change("PUT", textAtLimit, 204, "")}},
		{"markdown edit", "PATCH", `{"text":"**Готово**","text_format":"markdown"}`, 204, "", []maxExchange{lookup(200, message), change("PUT", `{"text":"<b>Готово</b>","format":"html"}`, 204, "")}},
		{"replace keyboard and preserve image", "PATCH", buttons, 204, "", []maxExchange{lookup(200, withMedia), change("PUT", `{"attachments":[{"type":"image","payload":{"token":"image-token"},"filename":""},{"type":"inline_keyboard","payload":{"buttons":[[{"type":"callback","text":"Go","payload":"go"},{"type":"link","text":"Site","url":"https://example.test"}]]},"filename":""}]}`, 200, `{"success":true}`)}},
		{"remove keyboard", "PATCH", `{"buttons":[]}`, 204, "", []maxExchange{lookup(200, withMedia), change("PUT", `{"attachments":[{"type":"image","payload":{"token":"image-token"},"filename":""}]}`, 204, "")}},
		{"cannot preserve attachment", "PATCH", buttons, 422, "message_unsupported", []maxExchange{lookup(200, strings.Replace(withMedia, "image-token", "", 1))}},
		{"too many attachments", "PATCH", buttons, 422, "message_unsupported", []maxExchange{lookup(200, manyAttachments)}},
		{"foreign chat", "PATCH", `{"text":"hello"}`, 404, "not_found", []maxExchange{lookup(200, strings.Replace(message, "-42", "-43", 1))}},
		{"wrong message", "PATCH", `{"text":"hello"}`, 502, "upstream_error", []maxExchange{lookup(200, strings.Replace(message, "id/1", "other", 1))}},
		{"lookup forbidden", "PATCH", `{"text":"hello"}`, 403, "forbidden", []maxExchange{lookup(403, "")}},
		{"delete", "DELETE", "", 204, "", []maxExchange{lookup(200, message), change("DELETE", "", 204, "")}},
		{"repeat delete", "DELETE", "", 204, "", []maxExchange{lookup(404, missing)}},
		{"deleted after lookup", "DELETE", "", 204, "", []maxExchange{lookup(200, message), change("DELETE", "", 404, missing)}},
		{"delete with body", "DELETE", "{}", 400, "invalid_request", nil},
		{"no edit fields", "PATCH", "{}", 400, "invalid_request", nil},
		{"null text", "PATCH", `{"text":null}`, 400, "invalid_request", nil},
		{"null buttons", "PATCH", `{"buttons":null}`, 400, "invalid_request", nil},
		{"format without text", "PATCH", `{"buttons":[],"text_format":"plain"}`, 400, "invalid_request", nil},
		{"text limit", "PATCH", `{"text":"` + strings.Repeat("я", 4001) + `"}`, 400, "invalid_request", nil},
		{"rendered markdown limit", "PATCH", `{"text_format":"markdown","text":"**` + strings.Repeat("я", 3994) + `**"}`, 400, "invalid_request", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := service{max: scriptedMAX(t, tc.max...)}
			response := gatewayRequest(s.routes(), tc.method, path, "application/json", "", tc.body)
			checkAPIResult(t, response, tc.status, tc.code, "")
		})
	}
}
