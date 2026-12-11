// Package telegram is Telegram as a Samrajya surface: a bot the person
// writes to. Each chat is a conversation (telegram:<chat id>); a reply goes
// to the message it answers. Updates are long-polled (no public webhook is
// needed) and stored together with the read position, so a restart neither
// loses nor repeats a message.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gopal-lohar/samrajya/mahamantri/bridge"
)

const apiURL = "https://api.telegram.org"

// maxText is Telegram's limit for one message; longer replies are split.
const maxText = 4096

// Receiver is where messages go: the bridge server.
type Receiver interface {
	ReceiveBatch(ins []bridge.Inbound, metaKey, metaValue string) error
	Meta(key string) string
}

// Bot is a Telegram bot as a surface.
type Bot struct {
	Token string
	// URL replaces Telegram's Bot API base (for testing).
	URL string
	// TrustedUsers are the user ids whose messages are taken as the
	// person's own. LimitedUsers' messages are taken too, untrusted (see
	// bridge.Inbound.Limited). Everyone else's are dropped and logged with
	// their id, so strangers cannot spend the account's usage and a new
	// person can be added after messaging the bot once.
	TrustedUsers map[int64]bool
	LimitedUsers map[int64]bool
	// Chats are group chats messages are also taken from (from trusted or
	// limited users only). Private chats with them always are.
	Chats map[int64]bool
	// ReceivedEmoji is the reaction a stored message gets; empty: none.
	ReceivedEmoji string
	Logger        *log.Logger
	Client        *http.Client
	// PollSeconds is getUpdates' long-poll timeout. Default 25.
	PollSeconds int
}

func (b *Bot) Name() string { return "telegram" }

const offsetKey = "telegram.offset"

type apiError struct {
	Code       int
	Desc       string
	RetryAfter int
}

func (e *apiError) Error() string { return fmt.Sprintf("telegram: %d %s", e.Code, e.Desc) }

// call calls a Bot API method with a JSON body.
func (b *Bot) call(ctx context.Context, method string, params any, out any) error {
	body, _ := json.Marshal(params)
	base := b.URL
	if base == "" {
		base = apiURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+b.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := b.Client
	if client == nil {
		client = &http.Client{Timeout: time.Duration(b.poll()+15) * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		// The URL holds the token: never let it reach a log.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("telegram %s: %w", method, err)
	}
	defer res.Body.Close()
	return decodeReply(method, res, out)
}

// decodeReply reads a Bot API reply into out, or the error it reports.
func decodeReply(method string, res *http.Response, out any) error {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	var reply struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return fmt.Errorf("telegram %s: %s", method, res.Status)
	}
	if !reply.OK {
		return &apiError{Code: reply.ErrorCode, Desc: reply.Description, RetryAfter: reply.Parameters.RetryAfter}
	}
	if out != nil {
		return json.Unmarshal(reply.Result, out)
	}
	return nil
}

func (b *Bot) poll() int {
	if b.PollSeconds <= 0 {
		return 25
	}
	return b.PollSeconds
}

type user struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

// label is who the user is, for the log: name and @username.
func (u user) label() string {
	l := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if u.Username != "" {
		l = strings.TrimSpace(l + " (@" + u.Username + ")")
	}
	if l == "" {
		l = "someone with no name"
	}
	return fmt.Sprintf("%q", l)
}

func (u user) name() string {
	n := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if n == "" {
		n = u.Username
	}
	return n
}

type file struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	Duration int    `json:"duration"`
}

type message struct {
	MessageID int64 `json:"message_id"`
	From      *user `json:"from"`
	Chat      struct {
		ID        int64  `json:"id"`
		Type      string `json:"type"`
		Title     string `json:"title"`
		FirstName string `json:"first_name"`
		Username  string `json:"username"`
	} `json:"chat"`
	Date     int64    `json:"date"`
	EditDate int64    `json:"edit_date"`
	Text     string   `json:"text"`
	Caption  string   `json:"caption"`
	Reply    *message `json:"reply_to_message"`
	Voice    *file    `json:"voice"`
	Audio    *file    `json:"audio"`
	Video    *file    `json:"video"`
	Document *file    `json:"document"`
	Photo    []file   `json:"photo"`
	// ReplyMarkup is the bot's buttons under the message (in a button
	// press, the pressed message's).
	ReplyMarkup *struct {
		InlineKeyboard [][]inlineButton `json:"inline_keyboard"`
	} `json:"reply_markup"`
}

type inlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
	Style        string `json:"style,omitempty"`
}

// callbackQuery is a press on one of the bot's buttons.
type callbackQuery struct {
	ID      string   `json:"id"`
	From    user     `json:"from"`
	Message *message `json:"message"`
	Data    string   `json:"data"`
}

type update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *message       `json:"message"`
	EditedMessage *message       `json:"edited_message"`
	CallbackQuery *callbackQuery `json:"callback_query"`
}

// Run polls for messages until ctx ends. A failing poll is retried with
// backoff; a 409 (another poller on this token) is logged loudly, since two
// pollers steal each other's messages.
func (b *Bot) Run(ctx context.Context, r Receiver) {
	// A webhook set on the bot would make getUpdates fail.
	if err := b.call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": false}, nil); err != nil {
		b.Logger.Printf("telegram: deleteWebhook: %v", err)
	}
	backoff := time.Second
	for ctx.Err() == nil {
		err := b.pollOnce(ctx, r)
		if err == nil {
			backoff = time.Second
			continue
		}
		if ctx.Err() != nil {
			return
		}
		var ae *apiError
		wait := backoff
		switch {
		case errors.As(err, &ae) && ae.Code == http.StatusConflict:
			b.Logger.Printf("telegram: another program is polling this bot (%v); give each mahamantri its own bot token", err)
			wait = time.Minute
		case errors.As(err, &ae) && ae.RetryAfter > 0:
			wait = time.Duration(ae.RetryAfter) * time.Second
		default:
			b.Logger.Printf("telegram: polling: %v (retrying in %s)", err, backoff)
			backoff = min(2*backoff, time.Minute)
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
}

func (b *Bot) pollOnce(ctx context.Context, r Receiver) error {
	offset, _ := strconv.ParseInt(r.Meta(offsetKey), 10, 64)
	var ups []update
	err := b.call(ctx, "getUpdates", map[string]any{
		"offset": offset, "timeout": b.poll(), "allowed_updates": []string{"message", "edited_message", "callback_query"},
	}, &ups)
	if err != nil || len(ups) == 0 {
		return err
	}
	var ins []bridge.Inbound
	var presses []press
	next := offset
	for _, u := range ups {
		next = max(next, u.UpdateID+1)
		if q := u.CallbackQuery; q != nil {
			p := b.press(q)
			if p.taken {
				ins = append(ins, p.in)
			} else {
				b.Logger.Printf("telegram: update %d (a button press) not taken - %s", u.UpdateID, p.why)
			}
			presses = append(presses, p)
			continue
		}
		m, edited := u.Message, false
		if m == nil {
			m, edited = u.EditedMessage, true
		}
		if m == nil {
			continue
		}
		in, ok, why := b.inbound(m, edited)
		if !ok {
			b.Logger.Printf("telegram: update %d not taken - %s", u.UpdateID, why)
			continue
		}
		ins = append(ins, in)
	}
	// The messages and the new offset are stored together: after a crash
	// either both are kept or the updates are fetched again (and kept
	// once, by id).
	if err := r.ReceiveBatch(ins, offsetKey, strconv.FormatInt(next, 10)); err != nil {
		return err
	}
	// Only once a press is stored is it answered: until then Telegram shows
	// it as pending, and a failed store fetches it again.
	for _, p := range presses {
		b.answerPress(ctx, p)
	}
	return nil
}

// A button the person has pressed: its message shows this instead of the
// buttons, and pressing it does nothing.
const chosenData = "chosen"

// press is a button press and what became of it.
type press struct {
	q     *callbackQuery
	in    bridge.Inbound
	label string
	taken bool
	why   string
}

// press turns a button press into a message: a reply to the pressed
// message whose body is the button's text, from whoever pressed it, under
// the same rules as a typed message.
func (b *Bot) press(q *callbackQuery) press {
	p := press{q: q}
	m := q.Message
	if m == nil || q.Data == "" || q.Data == chosenData {
		p.why = "a press on a chosen button or an old message"
		return p
	}
	if m.ReplyMarkup != nil {
		for _, row := range m.ReplyMarkup.InlineKeyboard {
			for _, bt := range row {
				if bt.CallbackData == q.Data {
					p.label = bt.Text
				}
			}
		}
	}
	if p.label == "" {
		p.why = "the pressed button is no longer on the message"
		return p
	}
	// The pressed message as the reply it is; the presser as its author.
	asked := *m
	typed := &message{MessageID: m.MessageID, From: &q.From, Chat: m.Chat, Date: m.Date, Text: p.label, Reply: &asked}
	in, ok, why := b.inbound(typed, false)
	if !ok {
		p.why = why
		return p
	}
	// One press per button counts: a second tap before the buttons go is
	// the same message.
	in.ID += ":press:" + q.Data
	in.Kind = "button"
	p.in, p.taken = in, true
	return p
}

// answerPress stops Telegram's spinner and, for a press taken, replaces the
// buttons with the one chosen, so the question shows its answer.
func (b *Bot) answerPress(ctx context.Context, p press) {
	text := ""
	if p.taken {
		text = "Sent: " + p.label
	}
	if err := b.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": p.q.ID, "text": truncateText(text, 190)}, nil); err != nil {
		b.Logger.Printf("telegram: answering a button press: %v", err)
	}
	if !p.taken {
		return
	}
	m := p.q.Message
	err := b.call(ctx, "editMessageReplyMarkup", map[string]any{
		"chat_id": m.Chat.ID, "message_id": m.MessageID,
		"reply_markup": map[string]any{"inline_keyboard": [][]inlineButton{{{Text: "✓ " + p.label, CallbackData: chosenData}}}},
	}, nil)
	if err != nil {
		b.Logger.Printf("telegram: marking %q chosen: %v", p.label, err)
	}
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// inbound turns a message into an Inbound, or says why it is not taken.
func (b *Bot) inbound(m *message, edited bool) (bridge.Inbound, bool, string) {
	switch {
	case m.From == nil || m.From.IsBot:
		return bridge.Inbound{}, false, "not from a person"
	case !b.TrustedUsers[m.From.ID] && !b.LimitedUsers[m.From.ID]:
		return bridge.Inbound{}, false, fmt.Sprintf("from %s, user id %d, who is not listed: to let them in, add %d to telegram.limitedUserIDs (or trustedUserIDs)",
			m.From.label(), m.From.ID, m.From.ID)
	case m.Chat.Type != "private" && !b.Chats[m.Chat.ID]:
		return bridge.Inbound{}, false, fmt.Sprintf("in chat %d, which is not listed (telegram.chatIDs)", m.Chat.ID)
	}
	chat := strconv.FormatInt(m.Chat.ID, 10)
	ref := strconv.FormatInt(m.MessageID, 10)
	title := m.Chat.Title
	if title == "" {
		title = "Telegram chat with " + m.From.name()
	}
	in := bridge.Inbound{
		ID: "telegram:" + chat + ":" + ref, Conversation: "telegram:" + chat, Title: title,
		Thread: ref, Kind: "message", Author: m.From.name(), AuthorID: strconv.FormatInt(m.From.ID, 10),
		Trusted: b.TrustedUsers[m.From.ID], Limited: !b.TrustedUsers[m.From.ID], Ref: ref,
	}
	body := m.Text
	if body == "" {
		body = m.Caption
	}
	if edited {
		in.ID += ":edit:" + strconv.FormatInt(m.EditDate, 10)
		in.Kind = "edit"
		body = "(edited an earlier message to:)\n" + body
	}
	if m.Reply != nil {
		in.InReplyTo = strconv.FormatInt(m.Reply.MessageID, 10)
		if q := m.Reply.Text; q != "" {
			if len(q) > 300 {
				q = q[:300] + "..."
			}
			body = "(replying to: " + strings.ReplaceAll(q, "\n", " ") + ")\n" + body
		}
	}
	add := func(kind string, f *file) {
		if f != nil {
			in.Attachments = append(in.Attachments, bridge.Attachment{Kind: kind, Ref: f.FileID, Name: f.FileName, Seconds: f.Duration})
		}
	}
	add("voice", m.Voice)
	add("audio", m.Audio)
	add("video", m.Video)
	add("document", m.Document)
	if len(m.Photo) > 0 {
		add("photo", &m.Photo[len(m.Photo)-1]) // the largest size
	}
	if body == "" && len(in.Attachments) == 0 {
		return bridge.Inbound{}, false, "nothing in it Samrajya reads (a sticker, a poll...)"
	}
	in.Body = body
	return in, true, ""
}

// Deliver sends body to the chat, as a reply to thread (a message id) if
// given, split into Telegram-sized messages. It returns the first one sent.
// A rate limit is waited out (briefly) rather than reported uncertain.
func (b *Bot) Deliver(ctx context.Context, conv, thread, body string) (bridge.Posted, error) {
	first, _, err := b.send(ctx, conv, thread, body, nil)
	return first, err
}

// DeliverButtons sends body with buttons under it (under its last part,
// when it is split). A press arrives as a reply to that message whose body
// is the button's text; it returns that message, so the reply goes where
// the message was posted from.
func (b *Bot) DeliverButtons(ctx context.Context, conv, thread, body string, buttons []bridge.Button) (bridge.Posted, error) {
	_, last, err := b.send(ctx, conv, thread, body, keyboard(buttons))
	return last, err
}

// keyboard lays buttons out: short choices side by side, up to three a
// row, longer ones each on a row of its own; links open, others answer.
func keyboard(buttons []bridge.Button) map[string]any {
	var rows [][]inlineButton
	short := len(buttons) <= 3
	for _, bt := range buttons {
		short = short && utf8.RuneCountInString(bt.Text) <= 14
	}
	for i, bt := range buttons {
		ib := inlineButton{Text: bt.Text}
		if bt.URL != "" {
			ib.URL = bt.URL
		} else {
			ib.CallbackData = "o" + strconv.Itoa(i)
		}
		switch bt.Style {
		case bridge.StyleDefault:
			ib.Style = "success"
		case bridge.StyleDanger:
			ib.Style = "danger"
		}
		if short && len(rows) > 0 {
			rows[0] = append(rows[0], ib)
		} else {
			rows = append(rows, []inlineButton{ib})
		}
	}
	return map[string]any{"inline_keyboard": rows}
}

// send posts body, split into Telegram-sized messages, the first a reply
// to thread and the last carrying markup if given. It returns the first and
// the last message sent.
func (b *Bot) send(ctx context.Context, conv, thread, body string, markup map[string]any) (bridge.Posted, bridge.Posted, error) {
	chat, ok := strings.CutPrefix(conv, "telegram:")
	if !ok || chat == "" {
		return bridge.Posted{}, bridge.Posted{}, fmt.Errorf("%q is not a Telegram conversation (telegram:<chat id>)", conv)
	}
	var first, last bridge.Posted
	parts := split(body, maxText)
	for i, part := range parts {
		params := map[string]any{"chat_id": chat, "text": part, "link_preview_options": map[string]any{"is_disabled": true}}
		if markup != nil && i == len(parts)-1 {
			params["reply_markup"] = markup
		}
		if thread != "" && i == 0 {
			if id, err := strconv.ParseInt(thread, 10, 64); err == nil {
				params["reply_parameters"] = map[string]any{"message_id": id, "allow_sending_without_reply": true}
			}
		}
		var sent struct {
			MessageID int64 `json:"message_id"`
		}
		err := b.call(ctx, "sendMessage", params, &sent)
		var ae *apiError
		if errors.As(err, &ae) && ae.RetryAfter > 0 && ae.RetryAfter <= 30 {
			select {
			case <-time.After(time.Duration(ae.RetryAfter) * time.Second):
			case <-ctx.Done():
				return first, last, ctx.Err()
			}
			err = b.call(ctx, "sendMessage", params, &sent)
		}
		if err != nil {
			if i > 0 {
				return first, last, fmt.Errorf("sent %d of the reply's parts, then: %w", i, err)
			}
			return first, last, err
		}
		id := strconv.FormatInt(sent.MessageID, 10)
		last = bridge.Posted{ID: id, Thread: id}
		if i == 0 {
			first = last
		}
	}
	return first, last, nil
}

// split cuts s into pieces of at most n bytes, at a line break or space
// where it can, never inside a character.
func split(s string, n int) []string {
	var out []string
	for len(s) > n {
		cut := n
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if i := strings.LastIndex(s[:cut], "\n"); i > n/2 {
			cut = i + 1
		} else if i := strings.LastIndex(s[:cut], " "); i > n/2 {
			cut = i + 1
		}
		out = append(out, s[:cut])
		s = s[cut:]
	}
	if s != "" || len(out) == 0 {
		out = append(out, s)
	}
	return out
}

// ShowBoard keeps the status board: it edits message if there is one, or
// posts the board silently and pins it. A board that can no longer be
// edited (deleted, say) is posted anew.
func (b *Bot) ShowBoard(ctx context.Context, conv, message, text string) (string, error) {
	chat, ok := strings.CutPrefix(conv, "telegram:")
	if !ok || chat == "" {
		return "", fmt.Errorf("%q is not a Telegram conversation (telegram:<chat id>)", conv)
	}
	text = truncateText(text, maxText-1)
	noPreview := map[string]any{"is_disabled": true}
	if id, err := strconv.ParseInt(message, 10, 64); err == nil {
		err := b.call(ctx, "editMessageText", map[string]any{"chat_id": chat, "message_id": id, "text": text, "link_preview_options": noPreview}, nil)
		var ae *apiError
		switch {
		case err == nil, errors.As(err, &ae) && strings.Contains(ae.Desc, "not modified"):
			return message, nil
		case !errors.As(err, &ae) || ae.Code != http.StatusBadRequest:
			return "", err // try again later, rather than post a second board
		}
		b.Logger.Printf("telegram: the board message %s cannot be edited (%v); posting a new one", message, err)
	}
	var sent struct {
		MessageID int64 `json:"message_id"`
	}
	if err := b.call(ctx, "sendMessage", map[string]any{"chat_id": chat, "text": text, "link_preview_options": noPreview, "disable_notification": true}, &sent); err != nil {
		return "", err
	}
	if err := b.call(ctx, "pinChatMessage", map[string]any{"chat_id": chat, "message_id": sent.MessageID, "disable_notification": true}, nil); err != nil {
		b.Logger.Printf("telegram: could not pin the board: %v", err)
	}
	return strconv.FormatInt(sent.MessageID, 10), nil
}

// Received reacts to the message.
func (b *Bot) Received(ctx context.Context, e bridge.Event) error {
	// A button press is answered on the button itself.
	if b.ReceivedEmoji == "" || e.MessageRef() == "" || e.Kind == "button" {
		return nil
	}
	if _, err := strconv.ParseInt(e.MessageRef(), 10, 64); err != nil {
		return nil
	}
	return b.React(ctx, e.Conversation, e.MessageRef(), b.ReceivedEmoji)
}

// React sets the bot's reaction on a message to emoji (replacing the one it
// had, such as the received mark). Telegram takes only its own set of
// reaction emoji and refuses others.
func (b *Bot) React(ctx context.Context, conv, message, emoji string) error {
	chat, ok := strings.CutPrefix(conv, "telegram:")
	if !ok || chat == "" {
		return fmt.Errorf("%q is not a Telegram conversation (telegram:<chat id>)", conv)
	}
	id, err := strconv.ParseInt(message, 10, 64)
	if err != nil {
		return fmt.Errorf("%q is not a Telegram message id", message)
	}
	return b.call(ctx, "setMessageReaction", map[string]any{
		"chat_id": chat, "message_id": id, "reaction": []map[string]string{{"type": "emoji", "emoji": emoji}},
	}, nil)
}

// Notify replies to the message.
func (b *Bot) Notify(ctx context.Context, e bridge.Event, text string) error {
	_, err := b.Deliver(ctx, e.Conversation, e.MessageRef(), text)
	return err
}

// Fetch downloads a file a message carried (its file id), for an agent to
// read.
func (b *Bot) Fetch(ctx context.Context, ref string) (string, []byte, error) {
	var f struct {
		FilePath string `json:"file_path"`
	}
	if err := b.call(ctx, "getFile", map[string]any{"file_id": ref}, &f); err != nil {
		return "", nil, err
	}
	base := b.URL
	if base == "" {
		base = apiURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/file/bot"+b.Token+"/"+f.FilePath, nil)
	if err != nil {
		return "", nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return "", nil, fmt.Errorf("telegram file: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("telegram file: %s", res.Status)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 20<<20))
	name := f.FilePath
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return name, data, err
}
