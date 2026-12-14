package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gopal-lohar/samrajya/mahamantri/bridge"
)

// Telegram's limits for a caption, for a photo and for an album; a bigger
// image goes as a document.
const (
	maxCaption = 1024
	maxPhoto   = 10 << 20
	maxAlbum   = 10
)

var (
	photoExt = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true}
	// An animated GIF or a short MP4 plays in the chat as an animation.
	animationExt = map[string]bool{".gif": true, ".mp4": true}
)

// kindOf is how Telegram is sent a file: "photo", "animation" or
// "document".
func kindOf(f bridge.File) string {
	ext := strings.ToLower(filepath.Ext(f.Name))
	switch {
	case photoExt[ext] && f.Size <= maxPhoto:
		return "photo"
	case animationExt[ext]:
		return "animation"
	}
	return "document"
}

// DeliverFiles sends files to the chat, each send a reply to thread:
// several images as one album, an animated GIF or MP4 as an animation that
// plays in the chat, anything else as documents (several as one album).
// Images come first, then animations, then documents. A short body goes as
// the first file's caption; a longer one, or one with link buttons (which
// an album cannot carry), is sent first as a message. It returns the first
// message sent, with the others in More.
func (b *Bot) DeliverFiles(ctx context.Context, conv, thread, body string, files []bridge.File, links []bridge.Button) (bridge.Posted, error) {
	chat, ok := strings.CutPrefix(conv, "telegram:")
	if !ok || chat == "" {
		return bridge.Posted{}, fmt.Errorf("%q is not a Telegram conversation (telegram:<chat id>)", conv)
	}
	var first bridge.Posted
	caption := ""
	body = strings.TrimSpace(body)
	if len(body) <= maxCaption && len(links) == 0 {
		caption = body
	} else {
		var err error
		if len(links) > 0 {
			first, _, err = b.send(ctx, conv, thread, body, keyboard(links))
		} else {
			first, err = b.Deliver(ctx, conv, thread, body)
		}
		if err != nil {
			return first, err
		}
	}
	byKind := map[string][]bridge.File{}
	for _, f := range files {
		byKind[kindOf(f)] = append(byKind[kindOf(f)], f)
	}
	var sends [][]bridge.File // each one message or one album
	for _, kind := range []string{"photo", "animation", "document"} {
		group := byKind[kind]
		if kind == "animation" { // an album cannot hold an animation
			for _, f := range group {
				sends = append(sends, []bridge.File{f})
			}
			continue
		}
		for len(group) > 0 {
			n := min(len(group), maxAlbum)
			sends = append(sends, group[:n])
			group = group[n:]
		}
	}
	sent := 0
	for _, group := range sends {
		ids, err := b.sendFiles(ctx, chat, thread, caption, group)
		if err != nil {
			if first.ID != "" || sent > 0 {
				return first, fmt.Errorf("sent part of the reply, then %s: %w", group[0].Name, err)
			}
			return first, fmt.Errorf("%s: %w", group[0].Name, err)
		}
		caption = ""
		sent++
		if first.ID == "" {
			first = bridge.Posted{ID: ids[0], Thread: ids[0]}
			ids = ids[1:]
		}
		first.More = append(first.More, ids...)
	}
	return first, nil
}

// sendFiles sends one file, or several of one kind as an album, and
// returns the ids of the messages sent (one per file). The caption is formatted (see format);
// if Telegram refuses that, it is sent again with the caption as plain
// text.
func (b *Bot) sendFiles(ctx context.Context, chat, thread, caption string, group []bridge.File) ([]string, error) {
	id, err := b.sendFilesAs(ctx, chat, thread, caption, true, group)
	if caption != "" && refused(err) {
		b.Logger.Printf("telegram: caption formatting refused (%v); sending it as plain text", err)
		id, err = b.sendFilesAs(ctx, chat, thread, caption, false, group)
	}
	return id, err
}

// sendFilesAs is sendFiles with the caption as HTML (h) or plain text. A
// rate limit is waited out once.
func (b *Bot) sendFilesAs(ctx context.Context, chat, thread, caption string, h bool, group []bridge.File) ([]string, error) {
	text := plain(caption)
	if h {
		text = format(caption)
	}
	fields := map[string]string{"chat_id": chat}
	if id, err := strconv.ParseInt(thread, 10, 64); err == nil {
		rp, _ := json.Marshal(map[string]any{"message_id": id, "allow_sending_without_reply": true})
		fields["reply_parameters"] = string(rp)
	}
	kind := kindOf(group[0])
	var method string
	var parts []part
	if len(group) == 1 {
		method = "send" + strings.ToUpper(kind[:1]) + kind[1:]
		parts = []part{{field: kind, file: group[0]}}
		if caption != "" {
			fields["caption"] = text
			if h {
				fields["parse_mode"] = "HTML"
			}
		}
	} else {
		method = "sendMediaGroup"
		var media []map[string]string
		for i, f := range group {
			name := "f" + strconv.Itoa(i)
			m := map[string]string{"type": kind, "media": "attach://" + name}
			if i == 0 && caption != "" {
				m["caption"] = text
				if h {
					m["parse_mode"] = "HTML"
				}
			}
			media = append(media, m)
			parts = append(parts, part{field: name, file: f})
		}
		mj, _ := json.Marshal(media)
		fields["media"] = string(mj)
	}
	var one struct {
		MessageID int64 `json:"message_id"`
	}
	var album []struct {
		MessageID int64 `json:"message_id"`
	}
	out := any(&one)
	if method == "sendMediaGroup" {
		out = &album
	}
	err := b.upload(ctx, method, fields, parts, out)
	var ae *apiError
	if errors.As(err, &ae) && ae.RetryAfter > 0 && ae.RetryAfter <= 30 {
		select {
		case <-time.After(time.Duration(ae.RetryAfter) * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		err = b.upload(ctx, method, fields, parts, out)
	}
	if err != nil {
		return nil, err
	}
	if method != "sendMediaGroup" {
		return []string{strconv.FormatInt(one.MessageID, 10)}, nil
	}
	if len(album) == 0 {
		return nil, fmt.Errorf("telegram %s: no messages sent", method)
	}
	ids := make([]string, len(album))
	for i, m := range album {
		ids[i] = strconv.FormatInt(m.MessageID, 10)
	}
	return ids, nil
}

// part is one file of a multipart upload, under its form field.
type part struct {
	field string
	file  bridge.File
}

// upload calls a Bot API method with fields and files, as a multipart form.
func (b *Bot) upload(ctx context.Context, method string, fields map[string]string, parts []part, out any) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	for _, p := range parts {
		if err := writeFile(mw, p); err != nil {
			return err
		}
	}
	mw.Close()
	base := b.URL
	if base == "" {
		base = apiURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+b.Token+"/"+method, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL holds the token
		}
		return fmt.Errorf("telegram %s: %w", method, err)
	}
	defer res.Body.Close()
	return decodeReply(method, res, out)
}

func writeFile(mw *multipart.Writer, p part) error {
	file, err := os.Open(p.file.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	w, err := mw.CreateFormFile(p.field, p.file.Name)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, file)
	return err
}
