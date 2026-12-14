package telegram

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gopal-lohar/samrajya/mahamantri/bridge"
)

// fakeAPI is the Bot API: it serves queued updates and records calls.
type fakeAPI struct {
	mu        sync.Mutex
	updates   []map[string]any
	calls     []string // "method json"
	limitOnce bool
	next      int64
	unpinErr  int // unpinChatMessage fails with this code
	// refuseHTML: text sent with parse_mode is refused, as Telegram refuses
	// HTML it cannot parse.
	refuseHTML bool
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	body, _ := io.ReadAll(r.Body)
	f.calls = append(f.calls, method+" "+string(body))
	ok := func(v any) { json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": v}) }
	if f.refuseHTML && strings.Contains(string(body), `"parse_mode"`) {
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: can't parse entities: unexpected end tag"})
		return
	}
	switch method {
	case "getUpdates":
		var p struct{ Offset int64 }
		json.Unmarshal(body, &p)
		var out []map[string]any
		for _, u := range f.updates {
			if int64(u["update_id"].(int)) >= p.Offset {
				out = append(out, u)
			}
		}
		ok(out)
	case "sendMessage":
		if f.limitOnce {
			f.limitOnce = false
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 429, "description": "Too Many Requests", "parameters": map[string]any{"retry_after": 1}})
			return
		}
		f.next++
		ok(map[string]any{"message_id": 500 + f.next})
	case "unpinChatMessage":
		if f.unpinErr != 0 {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": f.unpinErr, "description": "Bad Request: message to unpin not found"})
			return
		}
		ok(true)
	default:
		ok(true)
	}
}

func (f *fakeAPI) called(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, method+" ") {
			out = append(out, strings.TrimPrefix(c, method+" "))
		}
	}
	return out
}

func msg(update int, chat, from int64, chatType, text string) map[string]any {
	return map[string]any{"update_id": update, "message": map[string]any{
		"message_id": 10 + update, "date": 1, "text": text,
		"from": map[string]any{"id": from, "first_name": "Asha"},
		"chat": map[string]any{"id": chat, "type": chatType},
	}}
}

func setup(t *testing.T) (*fakeAPI, *Bot, *bridge.Server) {
	t.Helper()
	api := &fakeAPI{}
	ts := httptest.NewServer(api)
	t.Cleanup(ts.Close)
	store, err := bridge.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	quiet := log.New(io.Discard, "", 0)
	bot := &Bot{Token: "T", URL: ts.URL, TrustedUsers: map[int64]bool{7: true}, Chats: map[int64]bool{-100: true},
		ReceivedEmoji: "👀", Logger: quiet, PollSeconds: 1}
	srv := &bridge.Server{Store: store, Token: "x", Logger: quiet}
	srv.AddSurface(bot, bridge.Policy{})
	return api, bot, srv
}

func TestOnlyTrustedPeopleInAllowedChatsAreTaken(t *testing.T) {
	api, bot, srv := setup(t)
	api.updates = []map[string]any{
		msg(1, 7, 7, "private", "hello"),         // the person, in private
		msg(2, 9, 9, "private", "spam"),          // a stranger
		msg(3, -100, 7, "group", "in the group"), // the person, in a listed group
		msg(4, -200, 7, "group", "elsewhere"),    // the person, in another group
		msg(5, -100, 9, "group", "stranger"),     // a stranger, in the listed group
	}
	if err := bot.pollOnce(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
	p, _ := srv.Store.Pending(0)
	if len(p) != 2 || p[0].ID != "telegram:7:11" || p[1].ID != "telegram:-100:13" {
		t.Fatalf("pending %+v", p)
	}
	if p[0].Conversation != "telegram:7" || p[0].ThreadID != "11" || !p[0].Trusted || p[0].Owner() != bridge.MainAgent {
		t.Errorf("event %+v", p[0])
	}
	if srv.Meta(offsetKey) != "6" {
		t.Errorf("offset %q", srv.Meta(offsetKey))
	}
	// A restart that sees the same updates again (the offset was not
	// confirmed to Telegram) keeps nothing twice.
	srv.Store.SetMeta(offsetKey, "0")
	bot.pollOnce(context.Background(), srv)
	if again, _ := srv.Store.Pending(0); len(again) != 2 {
		t.Errorf("redelivery kept twice: %d", len(again))
	}
}

// A limited user is heard like the person, in private and in listed
// groups, but untrusted; a stranger is dropped and logged with their name
// and id, so they can be added.
func TestLimitedUsersAreTakenUntrustedAndStrangersLogged(t *testing.T) {
	api, bot, srv := setup(t)
	var logged strings.Builder
	bot.Logger = log.New(&logged, "", 0)
	bot.LimitedUsers = map[int64]bool{8: true}
	stranger := msg(4, 9, 9, "private", "hi, can I use you?")
	from := stranger["message"].(map[string]any)["from"].(map[string]any)
	from["first_name"], from["last_name"], from["username"] = "Ravi", "Kumar", "ravik"
	api.updates = []map[string]any{
		msg(1, 7, 7, "private", "hello"),         // the person
		msg(2, 8, 8, "private", "hi there"),      // a limited user, in private
		msg(3, -100, 8, "group", "in the group"), // a limited user, in a listed group
		stranger,
		msg(5, -200, 8, "group", "elsewhere"), // a limited user, in another group
	}
	if err := bot.pollOnce(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
	p, _ := srv.Store.Pending(0)
	if len(p) != 3 {
		t.Fatalf("pending %+v", p)
	}
	if !p[0].Trusted || p[0].Limited || !p[0].Privileged() {
		t.Errorf("the person's message lost its trust: %+v", p[0])
	}
	for _, e := range p[1:] {
		if e.Trusted || !e.Limited || e.Privileged() || e.Owner() != bridge.MainAgent || e.AuthorID != "8" {
			t.Errorf("limited message %+v", e)
		}
	}
	if !strings.Contains(bridge.RenderEvent(p[1]), "LIMITED access") {
		t.Errorf("rendered %q", bridge.RenderEvent(p[1]))
	}
	l := logged.String()
	if !strings.Contains(l, `"Ravi Kumar (@ravik)", user id 9`) || !strings.Contains(l, "add 9 to telegram.limitedUserIDs") {
		t.Errorf("stranger not logged usefully: %q", l)
	}
}

func TestRepliesVoiceAndEditsAreDescribed(t *testing.T) {
	_, bot, _ := setup(t)
	m := &message{MessageID: 20, From: &user{ID: 7, FirstName: "Asha"}, Caption: "listen",
		Voice: &file{FileID: "f-voice", Duration: 12}, Reply: &message{MessageID: 501, Text: "On it: drafting"}}
	m.Chat.ID, m.Chat.Type = 7, "private"
	in, ok, why := bot.inbound(m, false, nil)
	if !ok {
		t.Fatal(why)
	}
	if in.InReplyTo != "501" || len(in.Attachments) != 1 || in.Attachments[0].Kind != "voice" || in.Attachments[0].Seconds != 12 ||
		!strings.Contains(in.Body, "(replying to: On it: drafting)") || !strings.HasSuffix(in.Body, "listen") {
		t.Errorf("inbound %+v", in)
	}
	m.EditDate = 99
	ed, _, _ := bot.inbound(m, true, nil)
	if ed.ID != "telegram:7:20:edit:99" || ed.Kind != "edit" {
		t.Errorf("edit %+v", ed)
	}
	m.Voice, m.Caption, m.Reply = nil, "", nil
	if _, ok, _ := bot.inbound(m, false, nil); ok {
		t.Error("an empty message was taken")
	}
}

// A reply to a message that is a file says what it replies to too: the
// caption, which is where a short reply sent with files puts its text, or
// else what kind of file it was.
func TestRepliesToFilesCarryWhatTheyReplyTo(t *testing.T) {
	_, bot, _ := setup(t)
	cases := []struct {
		name  string
		reply *message
		want  string
	}{
		{"a GIF with a caption", &message{MessageID: 501, Caption: "Board PR is up.\nGIFs attached", Animation: &file{FileID: "g"}},
			"(replying to: Board PR is up. GIFs attached)\nship it"},
		{"a photo with no caption", &message{MessageID: 502, Photo: []file{{FileID: "p"}}}, "(replying to: a photo)\nship it"},
		{"a document with no caption", &message{MessageID: 503, Document: &file{FileID: "d", FileName: "plan.pdf"}},
			"(replying to: a document, plan.pdf)\nship it"},
	}
	for _, c := range cases {
		m := &message{MessageID: 20, From: &user{ID: 7, FirstName: "Asha"}, Text: "ship it", Reply: c.reply}
		m.Chat.ID, m.Chat.Type = 7, "private"
		in, ok, why := bot.inbound(m, false, nil)
		if !ok {
			t.Fatal(why)
		}
		if in.Body != c.want || in.InReplyTo != strconv.FormatInt(c.reply.MessageID, 10) {
			t.Errorf("reply to %s: body %q, in reply to %q", c.name, in.Body, in.InReplyTo)
		}
	}
}

// A reply to a file Samrajya sent without a caption (an album's second
// file, the second of two GIFs) says the text of the reply it was part of;
// a file Samrajya did not send, what kind of file it was.
func TestARepliesToACaptionlessFileQuotesWhatSamrajyaPosted(t *testing.T) {
	api, bot, srv := setup(t)
	if err := srv.Store.RecordPosted("telegram:7", "", "Board is up.\nGIFs attached", []string{"501", "502"}); err != nil {
		t.Fatal(err)
	}
	replyTo := func(update, to int) map[string]any {
		u := msg(update, 7, 7, "private", "ship it")
		u["message"].(map[string]any)["reply_to_message"] = map[string]any{"message_id": to, "date": 1,
			"chat": map[string]any{"id": 7, "type": "private"}, "animation": map[string]any{"file_id": "g"}}
		return u
	}
	api.updates = []map[string]any{replyTo(1, 502), replyTo(2, 900)}
	if err := bot.pollOnce(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
	p, _ := srv.Store.Pending(0)
	if len(p) != 2 {
		t.Fatalf("pending %+v", p)
	}
	if want := "(replying to: Board is up. GIFs attached)\nship it"; p[0].Body != want {
		t.Errorf("reply to our GIF: %q, want %q", p[0].Body, want)
	}
	if want := "(replying to: a GIF)\nship it"; p[1].Body != want {
		t.Errorf("reply to another GIF: %q, want %q", p[1].Body, want)
	}
}

// A sticker arrives as its emoji, with the sticker as a file to fetch, and
// a reply to one says which sticker it answers.
func TestStickersAreTakenAndQuoted(t *testing.T) {
	api, bot, srv := setup(t)
	stick := msg(1, 7, 7, "private", "")
	m := stick["message"].(map[string]any)
	m["sticker"] = map[string]any{"file_id": "st1", "emoji": "👍", "set_name": "Cats", "is_video": true}
	m["reply_to_message"] = map[string]any{"message_id": 5, "date": 1, "chat": map[string]any{"id": 7, "type": "private"}, "text": "Deployed."}
	toSticker := msg(2, 7, 7, "private", "this one")
	toSticker["message"].(map[string]any)["reply_to_message"] = map[string]any{"message_id": 11, "date": 1,
		"chat": map[string]any{"id": 7, "type": "private"}, "sticker": map[string]any{"file_id": "st1", "emoji": "👍"}}
	api.updates = []map[string]any{stick, toSticker}
	if err := bot.pollOnce(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
	p, _ := srv.Store.Pending(0)
	if len(p) != 2 {
		t.Fatalf("pending %+v", p)
	}
	if want := "(replying to: Deployed.)\n(sticker: 👍)"; p[0].Body != want {
		t.Errorf("sticker: %q, want %q", p[0].Body, want)
	}
	if a := p[0].Attachments; len(a) != 1 || a[0] != (bridge.Attachment{Kind: "sticker", Ref: "st1", Name: "sticker.webm"}) {
		t.Errorf("sticker attachments %+v", a)
	}
	if want := "(replying to: a sticker, 👍)\nthis one"; p[1].Body != want {
		t.Errorf("reply to a sticker: %q, want %q", p[1].Body, want)
	}
}

func TestDeliverRepliesSplitsAndWaitsOutARateLimit(t *testing.T) {
	api, bot, _ := setup(t)
	api.limitOnce = true
	long := strings.Repeat("word ", 1000) // 5000 bytes: two messages
	p, err := bot.Deliver(context.Background(), "telegram:7", "11", long)
	if err != nil {
		t.Fatal(err)
	}
	sent := api.called("sendMessage")
	if len(sent) != 3 { // the limited try, then two parts
		t.Fatalf("sent %d: %v", len(sent), sent)
	}
	if p.ID != "501" || !strings.Contains(sent[1], `"reply_parameters":{"allow_sending_without_reply":true,"message_id":11}`) ||
		strings.Contains(sent[2], "reply_parameters") {
		t.Errorf("posted %+v, sent %v", p, sent)
	}
	for _, part := range split(long, maxText) {
		if len(part) > maxText {
			t.Errorf("part of %d bytes", len(part))
		}
	}
	if _, err := bot.Deliver(context.Background(), "linear:x", "", "hi"); err == nil {
		t.Error("delivered to another surface's conversation")
	}
}

func TestReceivedReactsToTheMessage(t *testing.T) {
	api, bot, _ := setup(t)
	bot.Received(context.Background(), bridge.Event{Conversation: "telegram:7", Ref: "11"})
	if r := api.called("setMessageReaction"); len(r) != 1 || !strings.Contains(r[0], `"message_id":11`) || !strings.Contains(r[0], "👀") {
		t.Errorf("reactions %v", r)
	}
}

func TestReactSetsTheReaction(t *testing.T) {
	api, bot, _ := setup(t)
	if err := bot.React(context.Background(), "telegram:7", "110", "👍"); err != nil {
		t.Fatal(err)
	}
	r := api.called("setMessageReaction")
	if len(r) != 1 || !strings.Contains(r[0], `"chat_id":"7"`) || !strings.Contains(r[0], `"message_id":110`) || !strings.Contains(r[0], `"emoji":"👍"`) {
		t.Errorf("reactions %v", r)
	}
	if bot.React(context.Background(), "linear:x", "110", "👍") == nil || bot.React(context.Background(), "telegram:7", "abc", "👍") == nil {
		t.Error("reacted to something that is not a Telegram message")
	}
}

func TestErrorsNeverCarryTheToken(t *testing.T) {
	bot := &Bot{Token: "SECRET-TOKEN", URL: "http://127.0.0.1:1", Logger: log.New(io.Discard, "", 0)}
	_, err := bot.Deliver(context.Background(), "telegram:7", "", "hi")
	if err == nil || strings.Contains(err.Error(), "SECRET-TOKEN") {
		t.Errorf("error %v", err)
	}
}

// uploadAPI records multipart sends.
type uploadAPI struct {
	refuseHTML bool // a caption with parse_mode is refused
	mu         sync.Mutex
	sends      []string // "method field=filename caption=... reply=..."
	n          int64
}

func (u *uploadAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	desc := method
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.sends = append(u.sends, method+" "+string(body))
		u.n++
		n := u.n
		u.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 700 + n}})
		return
	}
	r.ParseMultipartForm(1 << 20)
	fields := slices.Sorted(maps.Keys(r.MultipartForm.File))
	for _, field := range fields {
		fh := r.MultipartForm.File[field]
		data, _ := io.ReadAll(must(fh[0].Open()))
		desc += " " + field + "=" + fh[0].Filename + ":" + string(data)
	}
	if u.refuseHTML && (r.FormValue("parse_mode") != "" || strings.Contains(r.FormValue("media"), "parse_mode")) {
		u.mu.Lock()
		u.sends = append(u.sends, "refused "+method)
		u.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: can't parse entities"})
		return
	}
	desc += " caption=" + r.FormValue("caption") + " reply=" + r.FormValue("reply_parameters")
	if m := r.FormValue("media"); m != "" {
		desc += " media=" + m
	}
	if m := r.FormValue("reply_markup"); m != "" {
		desc += " markup=" + m
	}
	u.mu.Lock()
	u.sends = append(u.sends, desc)
	u.n++
	n := u.n
	u.mu.Unlock()
	if method == "sendMediaGroup" {
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": []map[string]any{{"message_id": 700 + n}, {"message_id": 800 + n}}})
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 700 + n}})
}

func must[T any](v T, _ error) T { return v }

func TestFilesGoAsPhotosOrDocumentsWithTheCaption(t *testing.T) {
	api := &uploadAPI{}
	ts := httptest.NewServer(api)
	defer ts.Close()
	bot := &Bot{Token: "T", URL: ts.URL, Logger: log.New(io.Discard, "", 0)}
	dir := t.TempDir()
	shot, notes := filepath.Join(dir, "shot.PNG"), filepath.Join(dir, "notes.txt")
	os.WriteFile(shot, []byte("png"), 0o600)
	os.WriteFile(notes, []byte("txt"), 0o600)
	files := []bridge.File{{Path: shot, Name: "shot.PNG", Size: 3}, {Path: notes, Name: "notes.txt", Size: 3}}
	p, err := bot.DeliverFiles(context.Background(), "telegram:7", "11", "Here it is", files, nil)
	if err != nil || p.ID != "701" {
		t.Fatalf("posted %+v %v", p, err)
	}
	if len(api.sends) != 2 ||
		!strings.HasPrefix(api.sends[0], "sendPhoto photo=shot.PNG:png caption=Here it is reply={\"allow_sending_without_reply\":true,\"message_id\":11}") ||
		!strings.HasPrefix(api.sends[1], "sendDocument document=notes.txt:txt caption= reply=") {
		t.Errorf("sends %q", api.sends)
	}
}

func pressUpdate(update int, from int64, data string) map[string]any {
	return map[string]any{"update_id": update, "callback_query": map[string]any{
		"id": "q" + strconv.Itoa(update), "data": data,
		"from": map[string]any{"id": from, "first_name": "Asha"},
		"message": map[string]any{
			"message_id": 501, "date": 1, "text": "Keep the old filter?",
			"from": map[string]any{"id": 1, "is_bot": true, "first_name": "Bot"},
			"chat": map[string]any{"id": 7, "type": "private"},
			"reply_markup": map[string]any{"inline_keyboard": []any{[]any{
				map[string]any{"text": "Remove it", "callback_data": "o0", "style": "success"},
				map[string]any{"text": "Keep it", "callback_data": "o1"},
			}}},
		},
	}}
}

// Buttons go under the message, the default green; a press arrives as a
// reply to it saying the button's text, is answered, and the message then
// shows only what was chosen. A stranger's press is answered, not taken.
func TestButtonsAreSentAndAPressIsAReply(t *testing.T) {
	api, bot, srv := setup(t)
	p, err := bot.DeliverButtons(context.Background(), "telegram:7", "11", "Keep the old filter?",
		[]bridge.Button{{Text: "Remove it", Style: bridge.StyleDefault}, {Text: "Keep it"}, {Text: "PR", URL: "https://example.com/pr/1"}})
	if err != nil || p.ID != "501" {
		t.Fatalf("deliver: %+v %v", p, err)
	}
	sent := api.called("sendMessage")[0]
	for _, want := range []string{`"inline_keyboard":[[{"text":"Remove it","callback_data":"o0","style":"success"},{"text":"Keep it","callback_data":"o1"},{"text":"PR","url":"https://example.com/pr/1"}]]`,
		`"reply_parameters":{"allow_sending_without_reply":true,"message_id":11}`} {
		if !strings.Contains(sent, want) {
			t.Errorf("sent %s, lacks %s", sent, want)
		}
	}

	api.updates = []map[string]any{pressUpdate(1, 7, "o0"), pressUpdate(2, 7, "o0"), pressUpdate(3, 9, "o1")}
	if err := bot.pollOnce(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
	pend, _ := srv.Store.Pending(0)
	if len(pend) != 1 {
		t.Fatalf("pending %+v", pend)
	}
	e := pend[0]
	if e.ID != "telegram:7:501:press:o0" || e.Kind != "button" || e.InReplyTo != "501" || e.ThreadID != "501" ||
		e.Body != "(replying to: Keep the old filter?)\nRemove it" || !e.Trusted {
		t.Errorf("press %+v", e)
	}
	answers := api.called("answerCallbackQuery")
	if len(answers) != 3 || !strings.Contains(answers[0], `"text":"Sent: Remove it"`) || !strings.Contains(answers[2], `"text":""`) {
		t.Errorf("answers %q", answers)
	}
	if marks := api.called("editMessageReplyMarkup"); len(marks) == 0 || !strings.Contains(marks[0], `[[{"text":"✓ Remove it","callback_data":"chosen"}]]`) {
		t.Errorf("marked %q", marks)
	}
	if r := api.called("setMessageReaction"); len(r) != 0 {
		t.Errorf("reacted to a press: %q", r)
	}
	api.updates = []map[string]any{pressUpdate(4, 7, "chosen")}
	bot.pollOnce(context.Background(), srv)
	if again, _ := srv.Store.Pending(0); len(again) != 1 {
		t.Errorf("a press on the chosen mark was taken: %+v", again)
	}
	if ups := api.called("getUpdates"); !strings.Contains(ups[0], "callback_query") {
		t.Errorf("presses not asked for: %s", ups[0])
	}
}

// The old board is unpinned; a message no longer there to unpin is done
// with, and a failure to reach Telegram is reported to try again.
func TestTheOldBoardIsUnpinned(t *testing.T) {
	api, bot, _ := setup(t)
	ctx := context.Background()
	if err := bot.RemoveBoard(ctx, "telegram:7", "501"); err != nil {
		t.Fatal(err)
	}
	if p := api.called("unpinChatMessage"); len(p) != 1 || !strings.Contains(p[0], `"message_id":501`) || !strings.Contains(p[0], `"chat_id":"7"`) {
		t.Errorf("unpinned %q", p)
	}
	api.unpinErr = 400
	if err := bot.RemoveBoard(ctx, "telegram:7", "501"); err != nil {
		t.Errorf("gone: %v", err)
	}
	api.unpinErr = 502
	if err := bot.RemoveBoard(ctx, "telegram:7", "501"); err == nil {
		t.Error("an unreachable Telegram was taken as done")
	}
}

// Several images go as one album, an animated GIF or MP4 as an animation,
// several documents as one album; the caption rides on the first send.
func TestImagesGoAsOneAlbumAndGIFsAsAnimations(t *testing.T) {
	api := &uploadAPI{}
	ts := httptest.NewServer(api)
	defer ts.Close()
	bot := &Bot{Token: "T", URL: ts.URL, Logger: log.New(io.Discard, "", 0)}
	dir := t.TempDir()
	var files []bridge.File
	for _, name := range []string{"before.png", "flow.gif", "after.jpg", "notes.txt", "run.log", "steps.mp4"} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(name[:2]), 0o600)
		files = append(files, bridge.File{Path: p, Name: name, Size: 2})
	}
	p, err := bot.DeliverFiles(context.Background(), "telegram:7", "11", "Before and after", files, nil)
	if err != nil || p.ID != "701" || !slices.Equal(p.More, []string{"801", "702", "703", "704", "804"}) {
		t.Fatalf("posted %+v %v", p, err)
	}
	want := []string{
		`sendMediaGroup f0=before.png:be f1=after.jpg:af caption= reply={"allow_sending_without_reply":true,"message_id":11} media=[{"caption":"Before and after","media":"attach://f0","parse_mode":"HTML","type":"photo"},{"media":"attach://f1","type":"photo"}]`,
		`sendAnimation animation=flow.gif:fl caption= reply={"allow_sending_without_reply":true,"message_id":11}`,
		`sendAnimation animation=steps.mp4:st caption= reply={"allow_sending_without_reply":true,"message_id":11}`,
		`sendMediaGroup f0=notes.txt:no f1=run.log:ru caption= reply={"allow_sending_without_reply":true,"message_id":11} media=[{"media":"attach://f0","type":"document"},{"media":"attach://f1","type":"document"}]`,
	}
	if !slices.Equal(api.sends, want) {
		t.Errorf("sends\n%s\nwant\n%s", strings.Join(api.sends, "\n"), strings.Join(want, "\n"))
	}

	// With link buttons the text goes first, carrying them; the files follow
	// without a caption.
	api.sends = nil
	bot.DeliverFiles(context.Background(), "telegram:7", "11", "Ready to test", files[:1], []bridge.Button{{Text: "Open PR", URL: "https://example.com/pull/1"}})
	if len(api.sends) != 2 || !strings.Contains(api.sends[0], `"inline_keyboard":[[{"text":"Open PR","url":"https://example.com/pull/1"}]]`) ||
		!strings.HasPrefix(api.sends[1], "sendPhoto photo=before.png:be caption= ") {
		t.Errorf("sends with links %q", api.sends)
	}
}

// A message is corrected in place; typing is shown on request.
func TestEditAndTyping(t *testing.T) {
	api, bot, _ := setup(t)
	ctx := context.Background()
	if err := bot.Edit(ctx, "telegram:7", "501", "Fixed: 4 fields", []bridge.Button{{Text: "Open PR", URL: "https://example.com/pull/1"}}); err != nil {
		t.Fatal(err)
	}
	e := api.called("editMessageText")
	if len(e) != 1 || !strings.Contains(e[0], `"message_id":501`) || !strings.Contains(e[0], `"text":"Fixed: 4 fields"`) ||
		!strings.Contains(e[0], `"url":"https://example.com/pull/1"`) {
		t.Errorf("edits %q", e)
	}
	if bot.Edit(ctx, "telegram:7", "501", strings.Repeat("x", maxText+1), nil) == nil || bot.Edit(ctx, "telegram:7", "abc", "x", nil) == nil {
		t.Error("an edit too long, or of no message id, was sent")
	}
	if err := bot.Typing(ctx, "telegram:7"); err != nil {
		t.Fatal(err)
	}
	if ty := api.called("sendChatAction"); len(ty) != 1 || ty[0] != `{"action":"typing","chat_id":"7"}` {
		t.Errorf("typing %q", ty)
	}
}

// The menu lists the commands; the person's /status is answered at once
// and never stored for a session, a stranger's or another /word is a
// message like any other.
func TestMenuCommandsAreAnsweredAtOnce(t *testing.T) {
	api, bot, srv := setup(t)
	bot.LimitedUsers = map[int64]bool{8: true}
	bot.setCommands(context.Background())
	if c := api.called("setMyCommands"); len(c) != 1 || !strings.Contains(c[0], `{"command":"status","description":`) || !strings.Contains(c[0], `"command":"stop"`) {
		t.Errorf("menu %q", c)
	}
	api.updates = []map[string]any{
		msg(1, 7, 7, "private", "/status"),
		msg(2, -100, 7, "group", "/waiting@samrajya_bot"),
		msg(3, 8, 8, "private", "/status"),
		msg(4, 7, 7, "private", "/start"),
	}
	if err := bot.pollOnce(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
	p, _ := srv.Store.Pending(0)
	if len(p) != 2 || p[0].ID != "telegram:8:13" || p[1].ID != "telegram:7:14" {
		t.Errorf("pending %+v", p)
	}
	sent := api.called("sendMessage")
	if len(sent) != 2 || !strings.Contains(sent[0], `"message_id":11`) || !strings.Contains(sent[0], "Nothing running") ||
		!strings.Contains(sent[1], `"chat_id":"-100"`) || !strings.Contains(sent[1], "Nothing is waiting on you.") {
		t.Errorf("answers %q", sent)
	}
}
