// server.go
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tupinumboor/go-http-log"
	"github.com/tupinumboor/go-logger"
)

const (
	maxBody = 64 << 20
	maxFile = 20 << 20
	maxJSON = 1 << 20
)

type service struct {
	store               *storage
	max                 maxClient
	gatewayID, callback string
	wake                chan struct{}
	payloadOnce         sync.Once
	payloadSlots        chan struct{}
}

type apiError struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	Delivery          string `json:"delivery,omitempty"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
	AttachmentIndex   *int   `json:"attachment_index,omitempty"`
}
type apiResult struct {
	Status int       `json:"-"`
	Error  *apiError `json:"error,omitempty"`
	IDs    []string  `json:"message_ids,omitempty"`
}

func problem(status int, code, message, delivery string) apiResult {
	return apiResult{Status: status, Error: &apiError{Code: code, Message: message, Delivery: delivery}}
}
func (r apiResult) bytes() []byte { b, _ := json.Marshal(r); return b }
func (r apiResult) write(w http.ResponseWriter, send bool) {
	if r.Error != nil && !send {
		r.Error.Delivery = ""
	}
	if r.Error != nil && r.Error.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(r.Error.RetryAfterSeconds))
	}
	if r.Status == 204 {
		w.WriteHeader(204)
		return
	}
	writeJSON(w, r.Status, r.bytes())
}
func writeJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

type button struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	URL     string `json:"url,omitempty"`
	Payload string `json:"payload,omitempty"`
}
type filePart struct {
	Part        string `json:"part"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   *int64 `json:"size_bytes,omitempty"`
	data        []byte
}
type sendRequest struct {
	ChatID      string     `json:"chat_id"`
	Text        string     `json:"text,omitempty"`
	ReplyTo     string     `json:"reply_to,omitempty"`
	Buttons     [][]button `json:"buttons,omitempty"`
	Attachments []filePart `json:"attachments,omitempty"`
}

var errLimit = errors.New("size limit exceeded")

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errLimit
	}
	return data, err
}
func decode(data []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if !utf8.Valid(data) || len(bytes.TrimSpace(data)) == 0 || bytes.TrimSpace(data)[0] != '{' {
		return errors.New("expected JSON object")
	}
	if err := d.Decode(target); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("unexpected data after JSON object")
	}
	return nil
}

func invalid() apiResult { return problem(400, "invalid_request", "Invalid request", "not_sent") }
func badMedia() apiResult {
	return problem(415, "unsupported_media_type", "Unsupported Content-Type", "not_sent")
}
func tooLarge() apiResult {
	return problem(413, "attachment_too_large", "Attachment or request exceeds the size limit", "not_sent")
}

func parseSend(w http.ResponseWriter, r *http.Request) (sendRequest, apiResult) {
	var req sendRequest
	body := http.MaxBytesReader(w, r.Body, maxBody)
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return req, badMedia()
	}
	switch media {
	case "application/json":
		data, err := readLimited(body, maxJSON)
		if err != nil || decode(data, &req) != nil || len(req.Attachments) != 0 {
			return req, invalid()
		}
	case "multipart/form-data":
		if params["boundary"] == "" {
			return req, invalid()
		}
		reader := multipart.NewReader(body, params["boundary"])
		parts := map[string][]byte{}
		for {
			p, err := reader.NextRawPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return req, bodyError(err)
			}
			name := p.FormName()
			if _, exists := parts[name]; name == "" || exists {
				return req, invalid()
			}
			limit := int64(maxFile)
			if name == "message" {
				limit = maxJSON
			}
			if len(parts) >= 13 {
				return req, problem(422, "attachment_unsupported", "Too many attachment parts", "not_sent")
			}
			data, err := readLimited(p, limit)
			if err != nil {
				return req, bodyError(err)
			}
			if name == "message" {
				typ, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
				if typ != "application/json" {
					return req, invalid()
				}
			}
			parts[name] = data
		}
		if decode(parts["message"], &req) != nil {
			return req, invalid()
		}
		delete(parts, "message")
		for i := range req.Attachments {
			f := &req.Attachments[i]
			data, found := parts[f.Part]
			media, _, err := mime.ParseMediaType(f.ContentType)
			if !found || f.Filename == "" || strings.ContainsAny(f.Filename, "/\\\r\n") || err != nil || !strings.Contains(media, "/") || (f.SizeBytes != nil && *f.SizeBytes != int64(len(data))) {
				return req, invalid()
			}
			f.data = data
			delete(parts, f.Part)
		}
		if len(parts) != 0 {
			return req, invalid()
		}
	default:
		return req, badMedia()
	}
	if !chatNumber(req.ChatID) || (strings.TrimSpace(req.Text) == "" && len(req.Attachments) == 0) || !validButtons(req.Buttons) {
		return req, invalid()
	}
	if utf8.RuneCountInString(req.Text) > 4000 {
		return req, problem(422, "message_unsupported", "MAX text limit is 4000 characters", "not_sent")
	}
	count := len(req.Attachments)
	if len(req.Buttons) > 0 {
		count++
	}
	if count > 12 {
		return req, problem(422, "attachment_unsupported", "MAX allows up to 12 attachments including the keyboard", "not_sent")
	}
	if len(req.Attachments) > 1 {
		for _, file := range req.Attachments {
			kind := attachmentKind(file.ContentType)
			if kind == "file" || kind == "audio" {
				return req, problem(422, "attachment_unsupported", "MAX requires files and audio to be sent individually", "not_sent")
			}
		}
	}

	return req, apiResult{}
}

func bodyError(err error) apiResult {
	var maxErr *http.MaxBytesError
	if errors.Is(err, errLimit) || errors.As(err, &maxErr) {
		return tooLarge()
	}
	return invalid()
}

func validButtons(rows [][]button) bool {
	for _, row := range rows {
		if len(row) == 0 {
			return false
		}
		for _, b := range row {
			if strings.TrimSpace(b.Text) == "" || utf8.RuneCountInString(b.Text) > 128 {
				return false
			}
			switch b.Type {
			case "action":
				if b.URL != "" || len(b.Payload) == 0 || len(b.Payload) > 64 {
					return false
				}
			case "link":
				u, err := url.Parse(b.URL)
				if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || b.Payload != "" {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

func keyboard(rows [][]button) maxAttachment {
	for i, row := range rows {
		rows[i] = append([]button(nil), row...)
		for j := range rows[i] {
			if rows[i][j].Type == "action" {
				rows[i][j].Type = "callback"
			}
		}
	}
	return attachment("inline_keyboard", map[string]any{"buttons": rows})
}

func (s *service) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", s.send)
	mux.HandleFunc("PATCH /v1/chats/{chat_id}/messages/{message_id}", s.edit)
	mux.HandleFunc("DELETE /v1/chats/{chat_id}/messages/{message_id}", s.edit)
	mux.HandleFunc("POST /v1/chats/{chat_id}/typing", s.action)
	mux.HandleFunc("POST /v1/chats/{chat_id}/seen", s.action)
	mux.HandleFunc("POST /v1/interactions/{interaction_id}/answer", s.answer)
	return httplog.Handler(mux)
}

func (s *service) send(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if len(r.Header.Values("Idempotency-Key")) != 1 || len(key) < 1 || len(key) > 128 || strings.ContainsFunc(key, func(c rune) bool { return c < 33 || c > 126 }) {
		invalid().write(w, true)
		return
	}
	req, out := parseSend(w, r)
	if out.Status != 0 {
		out.write(w, true)
		return
	}
	canonical, _ := json.Marshal(req)
	hash := sha256.New()
	_, _ = hash.Write(canonical)
	for _, f := range req.Attachments {
		digest := sha256.Sum256(f.data)
		_, _ = hash.Write(digest[:])
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	fresh, old, status, body, err := s.store.reserve(r.Context(), key, digest)
	if err != nil {
		problem(500, "internal_error", "Idempotency store unavailable", "unknown").write(w, true)
		return
	}
	if !fresh {
		switch {
		case old != digest:
			problem(409, "idempotency_conflict", "Key already used with different content", "unknown").write(w, true)
		case status == 0:
			problem(409, "request_in_progress", "Request is still running", "unknown").write(w, true)
		default:
			var cached apiResult
			if json.Unmarshal(body, &cached) == nil && cached.Error != nil && cached.Error.RetryAfterSeconds > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(cached.Error.RetryAfterSeconds))
			}
			writeJSON(w, status, body)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	out = s.sendMAX(ctx, req)
	if out.Error != nil {
		logger.Error("Send to MAX failed: %s (%s)", out.Error.Code, out.Error.Delivery)
	} else {
		buttons := 0
		for _, row := range req.Buttons {
			buttons += len(row)
		}
		logger.Info("Sent to MAX: message (attachments=%d, buttons=%d)", len(req.Attachments), buttons)
	}
	save, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, err = s.store.ExecContext(save, "UPDATE sends_to_max SET status=?,body=?,finished=? WHERE key=?", out.Status, out.bytes(), time.Now().Unix(), key); err != nil {
		logger.Error("could not save send result: %v", err)
		problem(504, "delivery_unknown", "Could not save send result", "unknown").write(w, true)
		return
	}
	out.write(w, true)
}

func (s *service) sendMAX(ctx context.Context, req sendRequest) apiResult {
	body := map[string]any{}
	if req.Text != "" {
		body["text"] = req.Text
	}
	if req.ReplyTo != "" {
		body["link"] = map[string]string{"type": "reply", "mid": req.ReplyTo}
	}
	attachments := make([]maxAttachment, 0, len(req.Attachments)+1)
	for i, f := range req.Attachments {
		a, out := s.max.upload(ctx, f)
		if out.Status != 0 {
			out.Error.AttachmentIndex = &i
			return out
		}
		attachments = append(attachments, a)
	}
	if len(req.Buttons) > 0 {
		attachments = append(attachments, keyboard(req.Buttons))
	}
	if len(attachments) > 0 {
		body["attachments"] = attachments
	}
	for attempt := 0; ; attempt++ {
		delay := time.Duration(0)
		if attempt < 3 {
			delay = time.Duration(1<<attempt) * time.Second
		}
		res := s.max.call(ctx, "POST", "/messages", query("chat_id", req.ChatID), body, delay)
		if res.ok() {
			var reply struct{ Message maxMessage }
			if json.Unmarshal(res.body, &reply) == nil && reply.Message.Body.MID != "" {
				return apiResult{Status: 201, IDs: []string{reply.Message.Body.MID}}
			}
		}
		if res.status == 400 && res.code() == "attachment.not.ready" {
			if delay > 0 && pause(ctx, delay) {
				continue
			}
			return problem(502, "upstream_error", "MAX has not processed the attachment", "not_sent")
		}
		if res.err != nil || res.status < 400 || res.status >= 500 || res.status == 408 {
			return problem(504, "delivery_unknown", "MAX did not confirm message delivery", "unknown")
		}
		return platformError(res, false)
	}
}

func emptyRequest(r *http.Request) bool {
	var data [1]byte
	n, err := r.Body.Read(data[:])
	return n == 0 && err == io.EOF
}

func jsonBody(r *http.Request) ([]byte, apiResult) {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		return nil, badMedia()
	}
	b, err := readLimited(r.Body, maxJSON)
	if err != nil {
		return nil, invalid()
	}
	return b, apiResult{}
}

func (s *service) action(w http.ResponseWriter, r *http.Request) {
	chat := r.PathValue("chat_id")
	if !chatNumber(chat) || !emptyRequest(r) {
		invalid().write(w, false)
		return
	}
	action := "typing_on"
	if strings.HasSuffix(r.URL.Path, "/seen") {
		action = "mark_seen"
	}
	res := s.max.call(r.Context(), "POST", "/chats/"+chat+"/actions", nil, map[string]string{"action": action})
	if action == "mark_seen" && (res.status == 400 || res.status == 422) {
		problem(501, "unsupported", "MAX does not accept mark_seen", "").write(w, false)
		return
	}

	writeOperation(w, res)
}

func (s *service) answer(w http.ResponseWriter, r *http.Request) {
	body := map[string]string{}
	if r.ContentLength != 0 {
		b, out := jsonBody(r)
		if out.Status != 0 {
			out.write(w, false)
			return
		}
		var data struct {
			Text json.RawMessage `json:"text"`
		}
		if decode(b, &data) != nil {
			invalid().write(w, false)
			return
		}
		var text string
		if data.Text != nil && (bytes.Equal(data.Text, []byte("null")) || json.Unmarshal(data.Text, &text) != nil) {
			invalid().write(w, false)
			return
		}
		if text != "" {
			body["notification"] = text
		}
	}
	res := s.max.call(r.Context(), "POST", "/answers", query("callback_id", r.PathValue("interaction_id")), body)
	switch res.code() {
	case "callback.expired", "interaction.expired":
		problem(410, "interaction_expired", "Time to answer the button press has expired", "").write(w, false)
	default:
		if !res.ok() && (res.status == 400 || res.status == 422) {
			problem(502, "upstream_error", "MAX rejected the button answer", "").write(w, false)
			return
		}
		writeOperation(w, res)
	}
}

func writeOperation(w http.ResponseWriter, r maxResult) {
	var v struct{ Success bool }
	if r.ok() && (r.status == 204 || (json.Unmarshal(r.body, &v) == nil && v.Success)) {
		w.WriteHeader(204)
		return
	}
	platformError(r, false).write(w, false)
}

func (s *service) edit(w http.ResponseWriter, r *http.Request) {
	chat, mid := r.PathValue("chat_id"), r.PathValue("message_id")
	if !chatNumber(chat) || mid == "" {
		invalid().write(w, false)
		return
	}
	body := map[string]any{}
	if r.Method == "DELETE" {
		if !emptyRequest(r) {
			invalid().write(w, false)
			return
		}
	} else {
		data, out := jsonBody(r)
		if out.Status != 0 {
			out.write(w, false)
			return
		}
		var fields struct{ Text, Buttons json.RawMessage }
		if decode(data, &fields) != nil || (fields.Text == nil && fields.Buttons == nil) {
			invalid().write(w, false)
			return
		}
		if fields.Text != nil {
			var value string
			if bytes.Equal(fields.Text, []byte("null")) || json.Unmarshal(fields.Text, &value) != nil {
				invalid().write(w, false)
				return
			}
			if utf8.RuneCountInString(value) > 4000 {
				problem(422, "message_unsupported", "MAX text limit is 4000 characters", "").write(w, false)
				return
			}
			body["text"] = value
		}
		if fields.Buttons != nil {
			var rows [][]button
			if bytes.Equal(fields.Buttons, []byte("null")) || json.Unmarshal(fields.Buttons, &rows) != nil || !validButtons(rows) {
				invalid().write(w, false)
				return
			}
			body["buttons"] = rows
		}
	}
	res := s.max.call(r.Context(), "GET", "/messages/"+url.PathEscape(mid), nil, nil)
	if r.Method == "DELETE" && res.code() == "message.not.found" {
		w.WriteHeader(204)
		return
	}
	if !res.ok() {
		platformError(res, false).write(w, false)
		return
	}
	var msg maxMessage
	if json.Unmarshal(res.body, &msg) != nil || msg.Body.MID != mid || msg.Recipient.ChatID == "" {
		problem(502, "upstream_error", "Unexpected MAX message response", "").write(w, false)
		return
	}
	if msg.Recipient.ChatID.String() != chat {
		problem(404, "not_found", "Message is not in this chat", "").write(w, false)
		return
	}
	q := query("message_id", mid)
	if r.Method == "DELETE" {
		result := s.max.call(r.Context(), "DELETE", "/messages", q, nil)
		if result.code() == "message.not.found" {
			w.WriteHeader(204)
			return
		}
		writeOperation(w, result)
		return
	}
	if value, ok := body["buttons"]; ok {
		delete(body, "buttons")
		kept := make([]maxAttachment, 0, len(msg.Body.Attachments)+1)
		for _, a := range msg.Body.Attachments {
			if a.Type == "inline_keyboard" {
				continue
			}
			var payload struct{ Token string }
			_ = json.Unmarshal(a.Payload, &payload)
			switch a.Type {
			case "image", "file", "audio", "video":
				if payload.Token != "" {
					kept = append(kept, attachment(a.Type, map[string]string{"token": payload.Token}))
					continue
				}
			}
			problem(422, "message_unsupported", "MAX cannot preserve an existing attachment during keyboard edit", "").write(w, false)
			return
		}
		rows := value.([][]button)
		if len(rows) > 0 {
			kept = append(kept, keyboard(rows))
		}
		if len(kept) > 12 {
			problem(422, "message_unsupported", "MAX allows up to 12 attachments including the keyboard", "").write(w, false)
			return
		}
		body["attachments"] = kept
	}
	writeOperation(w, s.max.call(r.Context(), "PUT", "/messages", q, body))
}

func retryAfter(value string) int {
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return seconds
	}
	if date, err := http.ParseTime(value); err == nil && date.After(time.Now()) {
		return int(time.Until(date)/time.Second) + 1
	}
	return 0
}

func digestString(value string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(value))) }

func (s *service) acquirePayload(ctx context.Context) bool {
	s.payloadOnce.Do(func() { s.payloadSlots = make(chan struct{}, 4) })
	select {
	case s.payloadSlots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *service) releasePayload() { <-s.payloadSlots }
