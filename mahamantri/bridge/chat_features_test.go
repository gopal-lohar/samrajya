package bridge

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// richChat is a chat that also edits messages, shows typing and takes
// links with files, like Telegram.
type richChat struct {
	*buttonChat
	rmu    sync.Mutex
	typed  int
	edits  []string // "message body [links]"
	fileLn [][]Button
}

func (f *richChat) Typing(context.Context, string) error {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	f.typed++
	return nil
}

func (f *richChat) typings() int {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	return f.typed
}

func (f *richChat) Edit(_ context.Context, conv, message, body string, links []Button) error {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	l := ""
	for _, b := range links {
		l += " [" + b.Text + " " + b.URL + "]"
	}
	f.edits = append(f.edits, message+" "+body+l)
	return nil
}

func (f *richChat) DeliverFiles(ctx context.Context, conv, thread, body string, files []File, links []Button) (Posted, error) {
	f.rmu.Lock()
	f.fileLn = append(f.fileLn, links)
	f.rmu.Unlock()
	return f.fakeChat.DeliverFiles(ctx, conv, thread, body, files, links)
}

func richRig(t *testing.T) (*rig, *richChat) {
	r := newRig(t)
	chat := &richChat{buttonChat: &buttonChat{fakeChat: &fakeChat{}}}
	r.s.AddSurface(chat, chatPolicy)
	every := typingEvery
	typingEvery = 20 * time.Millisecond
	t.Cleanup(func() { typingEvery = every })
	return r, chat
}

// handTo hands agent's waiting events to its session, as its waiter would.
func handTo(t *testing.T, r *rig, agent string) {
	t.Helper()
	a := mustAgent(t, r, agent)
	hook := &client{t: t, url: r.url, token: "tok"}
	if code, out := hook.do("POST", "/v1/wait", map[string]any{"agent": agent, "secret": a.Secret, "now": true}); code != http.StatusOK || out["events"] == float64(0) {
		t.Fatalf("hand over: %d %v", code, out)
	}
}

// Typing shows from the moment a session is handed the message, not when
// it arrives, and stops when the reply is posted.
func TestTypingRunsFromHandOverToTheReply(t *testing.T) {
	r, chat := richRig(t)
	r.tick()
	main := r.attach(MainAgent)
	r.s.Receive(chatMsg("1", "what's the PR number?"))
	time.Sleep(60 * time.Millisecond)
	if chat.typings() != 0 || r.s.typingIn("chat:1") {
		t.Fatal("typing shown before any session took the message")
	}
	handTo(t, r, MainAgent)
	eventually(t, func() bool { return chat.typings() >= 2 }, "typing never shown, or not repeated")
	main.do("POST", "/v1/accept", map[string]any{"events": []string{"chat:1:1"}})
	if !r.s.typingIn("chat:1") {
		t.Fatal("answering on the spot stopped typing")
	}
	if code, out := main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "threadId": "1", "body": "#12"}); code != http.StatusOK {
		t.Fatalf("reply: %d %v", code, out)
	}
	if r.s.typingIn("chat:1") {
		t.Fatal("typing still shown after the reply")
	}
	n := chat.typings()
	time.Sleep(60 * time.Millisecond)
	if chat.typings() != n {
		t.Error("typing went on after the reply")
	}
}

// No typing for long work: it stops when the main takes the message into
// a task, when the session's turn ends, and after typingMax at most.
func TestTypingIsNotShownForLongWork(t *testing.T) {
	r, _ := richRig(t)
	r.tick()
	main := r.attach(MainAgent)
	r.s.Receive(chatMsg("1", "rebuild the settings page"))
	handTo(t, r, MainAgent)
	if !r.s.typingIn("chat:1") {
		t.Fatal("no typing")
	}
	main.do("POST", "/v1/accept", map[string]any{"events": []string{"chat:1:1"}, "newTask": map[string]any{"title": "Settings"}, "nextAction": "dispatch"})
	if r.s.typingIn("chat:1") {
		t.Error("typing kept for a message taken into a task")
	}

	r.s.Receive(chatMsg("2", "and?"))
	handTo(t, r, MainAgent)
	a := mustAgent(t, r, MainAgent)
	main.do("POST", "/v1/turn", map[string]any{"agent": MainAgent, "secret": a.Secret, "state": "end"})
	if r.s.typingIn("chat:1") {
		t.Error("typing kept after the turn ended")
	}

	max := typingMax
	typingMax = 50 * time.Millisecond
	defer func() { typingMax = max }()
	r.s.Receive(chatMsg("3", "hm"))
	handTo(t, r, MainAgent)
	eventually(t, func() bool { return !r.s.typingIn("chat:1") }, "typing not capped")
}

// A reply can correct an earlier message of the caller's in place; a
// worker cannot edit someone else's message, nor anything not posted.
func TestAReplyCanEditItsOwnEarlierMessage(t *testing.T) {
	r, chat := richRig(t)
	r.s.Receive(chatMsg("1", "tidy the settings page"))
	r.tick()
	main := r.attach(MainAgent)
	_, mainSaid := main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "threadId": "1", "body": "On it"})
	_, task := main.do("POST", "/v1/dispatch", map[string]any{"title": "Tidy settings", "brief": "do it", "conversation": "chat:1", "threadId": "1",
		"events": []string{"chat:1:1"}})
	w := task["agent"].(string)
	r.tick()
	wc := r.attach(w)
	_, out := wc.do("POST", "/v1/reply", map[string]any{"body": "Done: 3 fields"})
	mine := out["id"].(string)

	for name, req := range map[string]map[string]any{
		"the main's":  {"edit": mainSaid["id"], "body": "x"},
		"never sent":  {"edit": "m999", "body": "x"},
		"no body":     {"edit": mine},
		"with files":  {"edit": mine, "body": "x", "files": []string{"/etc/hostname"}},
		"with button": {"edit": mine, "body": "x", "buttons": []string{"Yes"}},
	} {
		if code, _ := wc.do("POST", "/v1/reply", req); code != http.StatusBadRequest && code != http.StatusForbidden {
			t.Errorf("%s: %d", name, code)
		}
	}
	code, out := wc.do("POST", "/v1/reply", map[string]any{"edit": mine, "body": "Done: 4 fields"})
	if code != http.StatusOK || out["edited"] != mine {
		t.Fatalf("edit: %d %v", code, out)
	}
	if len(chat.edits) != 1 || chat.edits[0] != mine+" Done: 4 fields" {
		t.Errorf("edits %q", chat.edits)
	}
	if n := len(chat.got()); n != 2 {
		t.Errorf("%d messages sent; the edit sent a new one", n)
	}
	said, _ := r.s.Store.Said(Task{ID: task["id"].(string)}, 10)
	if last := said[len(said)-1]; last.Kind != "chat_edit" || last.Status != Happened {
		t.Errorf("journaled %+v", last)
	}
	if code, _ := main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "edit": mine, "body": "Done: 5 fields"}); code != http.StatusOK {
		t.Errorf("the main editing a worker's message: %d", code)
	}
}

// A result can carry at most two link buttons, under a body; a surface
// without buttons gets them written out.
func TestLinkButtonsAreFewAndOnlyUnderABody(t *testing.T) {
	r, chat := richRig(t)
	r.tick()
	main := r.attach(MainAgent)
	pr := map[string]any{"text": "Open PR", "url": "https://example.com/pull/1"}
	for name, req := range map[string]map[string]any{
		"three":        {"body": "Done", "links": []any{pr, pr, pr}},
		"no body":      {"links": []any{pr}},
		"with buttons": {"body": "Done?", "links": []any{pr}, "buttons": []string{"Yes"}},
		"not a url":    {"body": "Done", "links": []any{map[string]any{"text": "PR", "url": "ENG-1"}}},
		"no text":      {"body": "Done", "links": []any{map[string]any{"url": "https://example.com"}}},
	} {
		req["conversation"] = "chat:1"
		if code, _ := main.do("POST", "/v1/reply", req); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	issue := map[string]any{"text": "Open issue", "url": "https://example.com/ENG-1"}
	if code, out := main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "body": "Done, ready to test", "links": []any{pr, issue}}); code != http.StatusOK {
		t.Fatalf("links: %d %v", code, out)
	}
	if len(chat.buttons) != 1 || chat.buttons[0][0] != (Button{Text: "Open PR", URL: "https://example.com/pull/1"}) || len(chat.buttons[0]) != 2 {
		t.Errorf("buttons %+v", chat.buttons)
	}
	shot := filepath.Join(t.TempDir(), "shot.png")
	os.WriteFile(shot, []byte("png"), 0o600)
	main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "body": "Done", "files": []string{shot}, "links": []any{pr}})
	if len(chat.fileLn) != 1 || len(chat.fileLn[0]) != 1 {
		t.Errorf("links with files %+v", chat.fileLn)
	}

	// The plain chat cannot show buttons: the links are written out.
	r2, plain := chatRig(t)
	r2.tick()
	m2 := r2.attach(MainAgent)
	if code, out := m2.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "body": "Done", "links": []any{pr}}); code != http.StatusOK {
		t.Fatalf("plain: %d %v", code, out)
	}
	if got := plain.got(); len(got) != 1 || !strings.HasSuffix(got[0], "Done\n\nOpen PR: https://example.com/pull/1") {
		t.Errorf("plain sent %q", got)
	}
}
