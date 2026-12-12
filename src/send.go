// send.go
package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tupinumboor/go-logger"
)

const maxSendTextRunes = 3500

func (s *service) sendMAX(ctx context.Context, key string, req sendRequest) apiResult {
	var parts []string
	if req.TextFormat == formatMarkdown && strings.TrimSpace(req.Text) != "" {
		parts = parseMAXMarkdown(req.Text).split(maxSendTextRunes)
	} else {
		parts = splitMAXText(req.Text)
	}
	files := make([]maxAttachment, 0, len(req.Attachments)+1)
	for i, f := range req.Attachments {
		a, out := s.max.upload(ctx, f)
		if out.Status != 0 {
			out.Error.AttachmentIndex = &i
			return out
		}
		files = append(files, a)
	}

	params := query("chat_id", req.ChatID)
	if req.LinkPreview == "disabled" {
		params.Set("disable_link_preview", "true")
	}
	ids := make([]string, 0, len(parts))
	for i, part := range parts {
		body := map[string]any{}
		if part != "" {
			body["text"] = part
			if req.TextFormat == formatMarkdown {
				body["format"] = "html"
			}
		}
		var attachments []maxAttachment
		if i == 0 {
			attachments = files
			if req.ReplyTo != "" {
				body["link"] = map[string]string{"type": "reply", "mid": req.ReplyTo}
			}
		}
		last := i == len(parts)-1
		if last && len(req.Buttons) > 0 {
			attachments = append(attachments, keyboard(req.Buttons))
		}
		if len(attachments) > 0 {
			body["attachments"] = attachments
		}
		id, out := s.sendMAXPart(ctx, params, body)
		if out.Error != nil {
			if len(ids) != 0 && out.Error.Delivery == "not_sent" {
				out.Status = 502
				out.Error.Code = "partial_delivery"
				out.Error.Delivery = "partial"
			}
			out.Error.IDs = ids
			return out
		}
		ids = append(ids, id)
		if !last {
			// Store the confirmed prefix before the next call can reach MAX.
			save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			progress := unconfirmedDelivery("Message delivery could not be confirmed", ids)
			_, err := s.store.ExecContext(save, "UPDATE sends_to_max SET body=? WHERE key=? AND status=0", progress.bytes(), key)
			cancel()
			if err != nil {
				logger.Error("Could not save send progress: %v", err)
				return unconfirmedDelivery("Could not save send progress", ids)
			}
		}
	}
	return apiResult{Status: 201, IDs: ids}
}

func (s *service) sendMAXPart(ctx context.Context, params url.Values, body map[string]any) (string, apiResult) {
	if ctx.Err() != nil {
		return "", problem(502, "upstream_error", "Send deadline reached before calling MAX", "not_sent")
	}
	for attempt := 0; ; attempt++ {
		delay := time.Duration(0)
		if attempt < 3 {
			delay = time.Duration(1<<attempt) * time.Second
		}
		res := s.max.call(ctx, "POST", "/messages", params, body, delay)
		if res.ok() {
			var reply struct{ Message maxMessage }
			if json.Unmarshal(res.body, &reply) == nil && reply.Message.Body.MID != "" {
				return reply.Message.Body.MID, apiResult{}
			}
		}
		if res.status == 400 && res.code() == "attachment.not.ready" {
			if delay > 0 && pause(ctx, delay) {
				continue
			}
			return "", problem(502, "upstream_error", "MAX has not processed the attachment", "not_sent")
		}
		if res.err != nil || res.status < 400 || res.status >= 500 || res.status == 408 {
			return "", unconfirmedDelivery("MAX did not confirm message delivery", nil)
		}
		return "", platformError(res, false)
	}
}

func unconfirmedDelivery(message string, ids []string) apiResult {
	out := problem(504, "delivery_unknown", message, "unknown")
	out.Error.IDs = ids
	return out
}

func splitMAXText(text string) []string {
	if utf8.RuneCountInString(text) <= maxSendTextRunes {
		return []string{text}
	}
	var parts []string
	remaining := []rune(text)
	for len(remaining) > maxSendTextRunes {
		end := maxTextBreak(remaining[:maxSendTextRunes])
		if remaining[end-1] == '\r' && remaining[end] == '\n' {
			end--
		}
		if part := string(remaining[:end]); strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
		remaining = remaining[end:]
	}
	if part := string(remaining); strings.TrimSpace(part) != "" {
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return []string{""}
	}
	return parts
}

func maxTextBreak(window []rune) int {
	var paragraph, line, word int
	var seenText, afterNewline bool
	for i, char := range window {
		if !unicode.IsSpace(char) {
			seenText, afterNewline = true, false
			continue
		}
		if !seenText {
			continue
		}
		word = i + 1
		if char == '\n' {
			line = i + 1
			if afterNewline {
				paragraph = line
			}
			afterNewline = true
		}
	}
	switch {
	case paragraph != 0:
		return paragraph
	case line != 0:
		return line
	case word != 0:
		return word
	default:
		return len(window)
	}
}
