// events.go
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tupinumboor/go-logger"
)

type maxMessage struct {
	Recipient struct {
		ChatID   json.Number `json:"chat_id"`
		ChatType string      `json:"chat_type"`
	}
	Sender struct {
		UserID json.Number `json:"user_id"`
	}
	Body struct {
		MID         string
		Seq         json.Number
		Text        *string
		Attachments []maxAttachment
	}
	Link struct {
		Type    string
		Message struct{ MID string }
	}
}

type maxUpdate struct {
	Type      string `json:"update_type"`
	Timestamp int64
	ChatID    json.Number `json:"chat_id"`
	MessageID string      `json:"message_id"`
	PostID    string      `json:"post_id"`
	Message   maxMessage
	Callback  struct {
		ID      string `json:"callback_id"`
		Payload string
		User    struct {
			UserID json.Number `json:"user_id"`
		}
	}
}

type event struct {
	Type             string      `json:"type"`
	GatewayID        string      `json:"gateway_id"`
	EventID          string      `json:"event_id"`
	ChatID           string      `json:"chat_id"`
	ChatType         string      `json:"chat_type,omitempty"`
	UserID           string      `json:"user_id,omitempty"`
	MessageID        string      `json:"message_id,omitempty"`
	Text             *string     `json:"text,omitempty"`
	ReplyTo          string      `json:"reply_to,omitempty"`
	InteractionID    string      `json:"interaction_id,omitempty"`
	Payload          *string     `json:"payload,omitempty"`
	Attachments      *[]filePart `json:"attachments,omitempty"`
	AttachmentErrors []string    `json:"attachment_errors,omitempty"`
}

type queuedUpdate struct {
	event       event
	raw         []byte
	attachments int
}

func normalize(gateway string, u maxUpdate) (event, bool) {
	msg := u.Message
	ev := event{GatewayID: gateway, ChatID: msg.Recipient.ChatID.String(), MessageID: msg.Body.MID}
	if ev.ChatID == "" {
		ev.ChatID = u.ChatID.String()
	}
	switch msg.Recipient.ChatType {
	case "dialog":
		ev.ChatType = "dialog"
	case "chat", "group":
		ev.ChatType = "group"
	case "channel":
		ev.ChatType = "channel"
	}
	switch u.Type {
	case "message_created", "message_edited":
		if ev.MessageID == "" {
			return ev, false
		}
		ev.Type = "message_received"
		identity := ev.MessageID
		ev.Text = msg.Body.Text
		if u.Type == "message_edited" {
			ev.Type = "message_edited"
			identity += ":" + strconv.FormatInt(u.Timestamp, 10)
			if ev.Text == nil {
				empty := ""
				ev.Text = &empty
			}
		}
		ev.EventID = ev.Type + ":" + digestString(identity)
		ev.UserID = msg.Sender.UserID.String()
		if msg.Link.Type == "reply" {
			ev.ReplyTo = msg.Link.Message.MID
		}
	case "message_removed":
		ev.Type = "message_deleted"
		ev.MessageID = u.MessageID
		if ev.MessageID == "" {
			ev.MessageID = u.PostID
		}
		if ev.MessageID == "" {
			return ev, false
		}
		ev.EventID = ev.Type + ":" + digestString(ev.MessageID)
	case "message_callback":
		ev.Type = "button_pressed"
		ev.InteractionID = u.Callback.ID
		ev.UserID = u.Callback.User.UserID.String()
		ev.Payload = &u.Callback.Payload
		if ev.InteractionID == "" || ev.UserID == "" {
			return ev, false
		}
		ev.EventID = ev.Type + ":" + digestString(ev.InteractionID)
	default:
		return ev, false
	}
	return ev, ev.ChatID != ""
}

func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *service) poll(ctx context.Context) {
	const initialDelay = 5 * time.Second
	delay := initialDelay
	for ctx.Err() == nil {
		err := s.pollOnce(ctx)
		if err == nil {
			delay = initialDelay
			continue
		}
		if ctx.Err() != nil {
			return
		}
		waitFor := delay
		var limited *pollRateLimit
		if errors.As(err, &limited) {
			waitFor = max(waitFor, limited.delay)
		}
		logger.Error("MAX polling failed: %v; retry in %s", err, waitFor)
		pause(ctx, waitFor)
		delay = min(delay*2, time.Minute)
	}
}

type pollRateLimit struct {
	delay time.Duration
}

func (*pollRateLimit) Error() string { return "MAX updates: HTTP 429" }

func (s *service) pollOnce(ctx context.Context) error {
	marker, err := s.store.marker(ctx)
	if err != nil {
		return err
	}
	q := url.Values{"timeout": {"60"}, "limit": {"100"}, "types": {"message_created,message_edited,message_removed,message_callback"}}
	if marker != "" {
		q.Set("marker", marker)
	}
	pollClient := s.max
	httpClient := *pollClient.http
	httpClient.Timeout = 75 * time.Second
	pollClient.http = &httpClient
	res := pollClient.call(ctx, "GET", "/updates", q, nil)
	if res.status == http.StatusTooManyRequests {
		seconds := retryAfter(res.header.Get("Retry-After"))
		if seconds == 0 {
			seconds = 30
		}
		return &pollRateLimit{delay: time.Duration(seconds) * time.Second}
	}
	if !res.ok() {
		return fmt.Errorf("MAX updates: %s", httpOutcome(res.status, res.err))
	}
	var batch struct {
		Marker  json.Number
		Updates []json.RawMessage
	}
	if json.Unmarshal(res.body, &batch) != nil || batch.Updates == nil {
		return errors.New("unexpected MAX updates response")
	}
	updates := make([]queuedUpdate, 0, len(batch.Updates))
	for _, raw := range batch.Updates {
		var u maxUpdate
		if json.Unmarshal(raw, &u) != nil {
			logger.Error("invalid MAX update")
			continue
		}
		if ev, ok := normalize(s.gatewayID, u); ok {
			updates = append(updates, queuedUpdate{event: ev, raw: raw, attachments: len(u.Message.Body.Attachments)})
		} else {
			logger.Debug("skipped MAX update type=%q", u.Type)
		}
	}
	if err = s.store.ingest(ctx, batch.Marker.String(), updates); err != nil {
		return err
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	if len(updates) == 0 && (batch.Marker.String() == marker || batch.Marker == "") {
		pause(ctx, 250*time.Millisecond)
	}
	return nil
}

func (s *service) deliver(ctx context.Context) {
	var workers sync.WaitGroup
	defer workers.Wait()
	var active sync.Map
	finished := make(chan struct{}, 1)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var pruneAt time.Time
	for ctx.Err() == nil {
		if time.Now().After(pruneAt) {
			if err := s.store.prune(ctx); err != nil && ctx.Err() == nil {
				logger.Error("Database cleanup failed: %v", err)
			}
			pruneAt = time.Now().Add(time.Hour)
		}
		chats, err := s.store.pendingChats(ctx)
		if err != nil && ctx.Err() == nil {
			logger.Error("Callback queue: %v", err)
		}
		for _, chat := range chats {
			if _, exists := active.LoadOrStore(chat, struct{}{}); exists {
				continue
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer func() {
					active.Delete(chat)
					select {
					case finished <- struct{}{}:
					default:
					}
				}()
				for ctx.Err() == nil {
					if err := s.deliverOnce(ctx, chat); err != nil {
						if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
							logger.Error("Callback queue: %v", err)
							pause(ctx, time.Second)
						}
						return
					}
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-finished:
		case <-tick.C:
		}
	}
}

func (s *service) deliverOnce(ctx context.Context, chat string) error {
	if !s.acquirePayload(ctx) {
		return ctx.Err()
	}
	held := true
	defer func() {
		if held {
			s.releasePayload()
		}
	}()
	var seq int64
	var media string
	var raw, body []byte
	err := s.store.QueryRowContext(ctx, `SELECT seq,source,body,COALESCE(content_type,'')
 FROM callbacks_to_app WHERE state='pending' AND chat=? ORDER BY seq LIMIT 1`, chat).Scan(&seq, &raw, &body, &media)
	if err != nil {
		return err
	}
	if media == "" {
		var u maxUpdate
		if err := json.Unmarshal(raw, &u); err != nil {
			return err
		}
		ev, ok := normalize(s.gatewayID, u)
		if ok {
			body, media, err = s.prepareEvent(ctx, ev, u.Message.Body.Attachments)
		}
		if err != nil {
			return err
		}
		if media == "" {
			_, err = s.store.ExecContext(ctx, "UPDATE callbacks_to_app SET state='skipped',source=NULL,finished=unixepoch() WHERE seq=?", seq)
			return err
		}
		if _, err = s.store.ExecContext(ctx, "UPDATE callbacks_to_app SET body=?,content_type=?,source=NULL WHERE seq=?", body, media, seq); err != nil {
			return err
		}
	}
	for attempt := 0; ; attempt = min(attempt+1, 6) {
		res := s.max.request(ctx, "POST", s.callback, media, bytes.NewReader(body), false, 64<<10, "APP | /v1/events/messenger")
		switch {
		case res.status == 204:
			_, err = s.store.ExecContext(ctx, "UPDATE callbacks_to_app SET state='delivered',body=NULL,content_type=NULL,finished=unixepoch() WHERE seq=?", seq)
			return err
		case res.status == 0 || res.status == 429 || res.status >= 500:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			delay := callbackRetryDelay(attempt, res.header.Get("Retry-After"))
			logger.Error("Callback delivery failed: %s; retry in %ds", httpOutcome(res.status, res.err), delay)
			body = nil
			s.releasePayload()
			held = false
			if !pause(ctx, time.Duration(delay)*time.Second) || !s.acquirePayload(ctx) {
				return ctx.Err()
			}
			held = true
			if err := s.store.QueryRowContext(ctx, "SELECT body FROM callbacks_to_app WHERE seq=?", seq).Scan(&body); err != nil {
				return err
			}
		default:
			logger.Error("Callback rejected: %s", httpOutcome(res.status, res.err))
			_, err = s.store.ExecContext(ctx, "UPDATE callbacks_to_app SET state='rejected',finished=unixepoch() WHERE seq=?", seq)
			return err
		}
	}
}

func (s *service) prepareEvent(ctx context.Context, ev event, attachments []maxAttachment) ([]byte, string, error) {
	files := make([]filePart, 0)
	failed := false
	var total int
	for i, a := range attachments {
		if a.Type == "inline_keyboard" || a.Type == "location" || a.Type == "contact" || a.Type == "share" {
			continue
		}
		f, failure := s.download(ctx, a, i)
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if failure == nil && total+len(f.data) > maxBody-maxJSON {
			failure = &attachmentFailure{"too_large", "combined attachment size exceeds limit"}
		}
		if failure != nil {
			failed = true
			if ev.Type == "message_received" {
				ev.AttachmentErrors = append(ev.AttachmentErrors, failure.code)
			}
			logger.Error("Attachment %d skipped: %s", i+1, failure.detail)
			continue
		}
		total += len(f.data)
		files = append(files, f)
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if ev.Type == "message_edited" && failed {
		files = nil
	}
	if ev.Type == "message_received" && len(files) == 0 && len(ev.AttachmentErrors) == 0 &&
		(ev.Text == nil || *ev.Text == "") {
		return nil, "", nil
	}
	if len(files) > 0 || (ev.Type == "message_edited" && !failed) {
		ev.Attachments = &files
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return nil, "", err
	}
	if len(files) == 0 {
		return raw, "application/json", nil
	}
	var out bytes.Buffer
	writer := multipart.NewWriter(&out)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="event"`)
	header.Set("Content-Type", "application/json")
	p, err := writer.CreatePart(header)
	if err != nil {
		return nil, "", err
	}
	if _, err = p.Write(raw); err != nil {
		return nil, "", err
	}
	for _, f := range files {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": f.Part, "filename": f.Filename}))
		header.Set("Content-Type", f.ContentType)
		part, err := writer.CreatePart(header)
		if err != nil {
			return nil, "", err
		}
		if _, err = part.Write(f.data); err != nil {
			return nil, "", err
		}
	}
	if err = writer.Close(); err != nil {
		return nil, "", err
	}
	return out.Bytes(), writer.FormDataContentType(), nil
}

type attachmentFailure struct {
	code   string
	detail string
}

func (s *service) download(ctx context.Context, a maxAttachment, index int) (filePart, *attachmentFailure) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var payload struct{ URL, Token, Filename string }
	if json.Unmarshal(a.Payload, &payload) != nil {
		return filePart{}, &attachmentFailure{"download_failed", "download URL is missing or invalid"}
	}
	if payload.URL == "" && a.Type == "video" && payload.Token != "" {
		info := s.max.call(ctx, "GET", "/videos/"+url.PathEscape(payload.Token), nil, nil)
		var video struct{ URLs map[string]string }
		if info.ok() && json.Unmarshal(info.body, &video) == nil {
			for _, quality := range []string{"mp4_1080", "mp4_720", "mp4_480", "mp4_360", "mp4_240", "mp4_144"} {
				if video.URLs[quality] != "" {
					payload.URL = video.URLs[quality]
					break
				}
			}
		}
	}
	if !validMediaURL(payload.URL) {
		return filePart{}, &attachmentFailure{"download_failed", "download URL is missing or invalid"}
	}
	limit := s.downloadFileLimit
	if limit == 0 {
		limit = defaultDownloadFileLimit
	}
	var failure string
	for attempt := 0; attempt < 3; attempt++ {
		res := s.max.request(ctx, "GET", payload.URL, "", nil, false, limit, "MAX | media download")
		if res.ok() {
			contentType, _, _ := mime.ParseMediaType(res.header.Get("Content-Type"))
			if contentType == "" {
				contentType = "application/octet-stream"
			}
			name := a.Filename
			if name == "" {
				name = payload.Filename
			}
			if name == "" {
				u, _ := url.Parse(payload.URL)
				name = path.Base(u.Path)
			}
			name = path.Base(strings.ReplaceAll(name, "\\", "/"))
			if name == "." || name == ".." || name == "/" || strings.ContainsAny(name, "\r\n\x00") {
				name = fmt.Sprintf("attachment-%d", index+1)
			}
			size := int64(len(res.body))
			return filePart{Part: fmt.Sprintf("file_%d", index+1), Filename: name, ContentType: contentType, SizeBytes: &size, data: res.body}, nil
		}
		failure = fmt.Sprintf("%s, %d bytes downloaded", httpOutcome(res.status, res.err), len(res.body))
		if errors.Is(res.err, errLimit) {
			return filePart{}, &attachmentFailure{"too_large", failure}
		}
		if attempt == 2 || !pause(ctx, time.Duration(1<<attempt)*time.Second) {
			break
		}
	}
	return filePart{}, &attachmentFailure{"download_failed", failure}
}

func eventLabel(kind string) string {
	switch kind {
	case "message_received":
		return "message"
	case "button_pressed":
		return "button press"
	case "message_edited":
		return "message edit"
	case "message_deleted":
		return "message deletion"
	default:
		return "event"
	}
}

func callbackRetryDelay(attempts int, retryHeader string) int {
	return max(min(1<<min(attempts, 6), 60), retryAfter(retryHeader))
}
