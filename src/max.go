// max.go
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tupinumboor/go-logger"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type maxClient struct {
	base, token string
	http        *http.Client
}

type maxResult struct {
	status int
	header http.Header
	body   []byte
	err    error
}

func (m maxClient) call(ctx context.Context, method, path string, query url.Values, body any, retryDelay ...time.Duration) maxResult {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return maxResult{err: err}
		}
	}
	endpoint := m.base + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	return m.request(ctx, method, endpoint, "application/json", bytes.NewReader(data), true, 4<<20, "MAX | "+maxLogPath(path), retryDelay...)
}

func (m maxClient) request(ctx context.Context, method, endpoint, media string, body io.Reader, auth bool, limit int64, label string, retryDelay ...time.Duration) (result maxResult) {
	start := time.Now()
	defer func() {
		if !logger.DebugEnabled() {
			return
		}
		details := ""
		if label == "MAX | media download" {
			details = fmt.Sprintf(", %d bytes", len(result.body))
		}
		if label == "MAX | /updates" && result.ok() {
			var batch struct{ Updates []json.RawMessage }
			if json.Unmarshal(result.body, &batch) == nil {
				details = fmt.Sprintf(", %d updates", len(batch.Updates))
			}
		}
		if result.status == 400 && result.code() == "attachment.not.ready" {
			details = ", attachment.not.ready"
			if len(retryDelay) > 0 && retryDelay[0] > 0 && ctx.Err() == nil {
				details += fmt.Sprintf(", retry in %s", retryDelay[0])
			}
		}
		if details != "" || result.err != nil {
			target, path, _ := strings.Cut(label, " | ")
			logger.Debug("GATEWAY -> %s | %s %s -> %s (%s%s)", target, method, path, httpOutcome(result.status, result.err), time.Since(start).Round(time.Millisecond), details)
		}
	}()
	client := m.http
	download := label == "MAX | media download"
	var stopIdle func()
	var cancel context.CancelCauseFunc
	if download {
		copy := *client
		copy.Timeout = 0
		client = &copy
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		stopIdle = downloadTimer(cancel)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if stopIdle != nil {
		defer stopIdle()
	}
	if err != nil {
		return maxResult{err: err}
	}
	if auth {
		req.Header.Set("Authorization", m.token)
	}
	if media != "" {
		req.Header.Set("Content-Type", media)
	}
	res, err := client.Do(req)
	if stopIdle != nil {
		stopIdle()
	}
	if download && errors.Is(context.Cause(ctx), errDownloadIdle) {
		err = errDownloadIdle
	}
	if err != nil {
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		if download && errors.Is(err, context.DeadlineExceeded) {
			err = errDownloadBudget
		}
		return maxResult{err: err}
	}
	defer res.Body.Close()
	var reader io.Reader = res.Body
	if download {
		reader = downloadReader{reader: reader, cancel: cancel}
	}
	data, err := readLimited(reader, limit)
	if download && errors.Is(context.Cause(ctx), errDownloadIdle) {
		err = errDownloadIdle
	}
	if download && errors.Is(err, context.DeadlineExceeded) {
		err = errDownloadBudget
	}
	return maxResult{status: res.StatusCode, header: res.Header, body: data, err: err}
}

func (r maxResult) ok() bool { return r.err == nil && r.status >= 200 && r.status < 300 }
func (r maxResult) code() string {
	var v struct{ Code string }
	_ = json.Unmarshal(r.body, &v)
	return v.Code
}

func query(key, value string) url.Values { return url.Values{key: {value}} }

func platformError(r maxResult, upload bool) apiResult {
	code := strings.ToLower(r.code())
	if r.status == 429 {
		name := "rate_limited"
		if upload && strings.Contains(code, "quota") {
			name = "attachment_quota_exceeded"
		}
		out := problem(429, name, "MAX rate limit", "not_sent")
		if delay := retryAfter(r.header.Get("Retry-After")); delay > 0 {
			out.Error.RetryAfterSeconds = delay
		}
		return out
	}
	switch r.status {
	case 403:
		return problem(403, "forbidden", "MAX refused the operation", "not_sent")
	case 404:
		return problem(404, "not_found", "MAX resource was not found", "not_sent")
	case 413:
		if upload {
			return problem(413, "attachment_too_large", "MAX rejected the file size", "not_sent")
		}
	case 400, 415, 422:
		if upload {
			return problem(422, "attachment_unsupported", "MAX rejected the attachment", "not_sent")
		}
		if r.code() != "" {
			return problem(422, "message_unsupported", "MAX rejected the requested message operation", "not_sent")
		}
	}
	return problem(502, "upstream_error", "MAX request failed", "not_sent")
}

type maxAttachment struct {
	Type     string          `json:"type"`
	Payload  json.RawMessage `json:"payload"`
	Filename string          `json:"filename"`
}

func attachment(kind string, payload any) maxAttachment {
	raw, _ := json.Marshal(payload)
	return maxAttachment{Type: kind, Payload: raw}
}

func (m maxClient) upload(ctx context.Context, f filePart) (maxAttachment, apiResult) {
	kind := attachmentKind(f.ContentType)
	res := m.call(ctx, "POST", "/uploads", query("type", kind), nil)
	if !res.ok() {
		return maxAttachment{}, platformError(res, true)
	}
	return m.uploadFile(ctx, f, kind, res)
}

func attachmentKind(contentType string) string {
	for _, candidate := range []string{"image", "audio", "video"} {
		if strings.HasPrefix(strings.ToLower(contentType), candidate+"/") {
			return candidate
		}
	}
	return "file"
}

func (m maxClient) uploadFile(ctx context.Context, f filePart, kind string, res maxResult) (maxAttachment, apiResult) {
	var init struct{ URL, Token string }
	if json.Unmarshal(res.body, &init) != nil || !validMediaURL(init.URL) {
		return maxAttachment{}, problem(502, "upstream_error", "Unexpected MAX upload response", "not_sent")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("data", f.Filename)
	if err == nil {
		_, err = part.Write(f.data)
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		return maxAttachment{}, problem(500, "internal_error", "Could not encode file upload", "not_sent")
	}
	// The upload URL is issued by MAX and includes its own upload credentials.
	res = m.request(ctx, "POST", init.URL, writer.FormDataContentType(), &body, true, 1<<20, "MAX | media upload")
	if !res.ok() {
		return maxAttachment{}, platformError(res, true)
	}
	var uploaded struct {
		Token  string
		Photos map[string]struct{ Token string }
	}
	_ = json.Unmarshal(res.body, &uploaded)
	token := uploaded.Token
	if token == "" && len(uploaded.Photos) == 1 {
		for _, photo := range uploaded.Photos {
			token = photo.Token
		}
	}
	if token == "" {
		token = init.Token
	}
	if token == "" {
		return maxAttachment{}, problem(502, "upstream_error", "MAX upload token is missing", "not_sent")
	}
	return attachment(kind, map[string]string{"token": token}), apiResult{}
}

func validMediaURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func chatNumber(value string) bool {
	n, err := strconv.ParseInt(value, 10, 64)
	return err == nil && strconv.FormatInt(n, 10) == value
}

var (
	errDownloadIdle   = errors.New("download stalled for 15s")
	errDownloadBudget = errors.New("2m download budget exhausted")
)

func downloadTimer(cancel context.CancelCauseFunc) func() {
	done := make(chan struct{})
	timer := time.AfterFunc(15*time.Second, func() { cancel(errDownloadIdle); close(done) })
	return sync.OnceFunc(func() {
		if !timer.Stop() {
			<-done
		}
	})
}

type downloadReader struct {
	reader io.Reader
	cancel context.CancelCauseFunc
}

func (r downloadReader) Read(p []byte) (int, error) {
	stop := downloadTimer(r.cancel)
	defer stop()
	return r.reader.Read(p)
}
