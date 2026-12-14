package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeChat is a chat surface (like Telegram): a conversation per chat,
// replies to a message by its id.
type fakeChat struct {
	mu   sync.Mutex
	sent []string // "chat replyTo body"
	seen []string
	reac []string // "chat message emoji"
	n    int
	fail bool
}

func (f *fakeChat) Name() string { return "chat" }

func (f *fakeChat) Deliver(_ context.Context, conv, thread, body string) (Posted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return Posted{}, errors.New("down")
	}
	f.n++
	f.sent = append(f.sent, strings.TrimPrefix(conv, "chat:")+" "+thread+" "+body)
	id := fmt.Sprintf("m%d", 100+f.n)
	return Posted{ID: id, Thread: id}, nil
}

func (f *fakeChat) React(_ context.Context, conv, message, emoji string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("down")
	}
	f.reac = append(f.reac, strings.TrimPrefix(conv, "chat:")+" "+message+" "+emoji)
	return nil
}

func (f *fakeChat) reactions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reac...)
}

func (f *fakeChat) Received(_ context.Context, e Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, e.ID)
	return nil
}

func (f *fakeChat) Notify(ctx context.Context, e Event, text string) error {
	_, err := f.Deliver(ctx, e.Conversation, e.MessageRef(), text)
	return err
}

func (f *fakeChat) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

var chatPolicy = Policy{NudgeAfter: 2 * time.Minute}

func chatMsg(id, text string) Inbound {
	return Inbound{ID: "chat:1:" + id, Conversation: "chat:1", Title: "Chat with Asha", Thread: id, Ref: id,
		Kind: "message", Author: "Asha", AuthorID: "7", Trusted: true, Body: text}
}

func chatRig(t *testing.T) (*rig, *fakeChat) {
	r := newRig(t)
	chat := &fakeChat{}
	r.s.AddSurface(chat, chatPolicy)
	return r, chat
}

func ownerOf(t *testing.T, s *Store, id string) string {
	t.Helper()
	e, err := s.Event(id)
	if err != nil {
		t.Fatal(err)
	}
	return e.Owner()
}

// A chat message goes to the main; the main dispatches from it without
// giving the chat away: the worker reports in the chat, the chat's next
// message still goes to the main, and a reply to the worker's message goes
// to the worker.
func TestAChatStaysWithTheMainWhileItsWorkersReportThere(t *testing.T) {
	r, chat := chatRig(t)
	r.s.Receive(chatMsg("1", "please write the release notes"))
	if o := ownerOf(t, r.s.Store, "chat:1:1"); o != MainAgent {
		t.Fatalf("chat message went to %s", o)
	}
	r.tick()
	main := r.attach(MainAgent)
	code, task := main.do("POST", "/v1/dispatch", map[string]any{"title": "Release notes", "brief": "write them", "conversation": "chat:1", "threadId": "1",
		"events": []string{"chat:1:1"}})
	if code != http.StatusOK {
		t.Fatalf("dispatch: %d %v", code, task)
	}
	// The message that asked for it is the worker's task's, not left with the main.
	if e, _ := r.s.Store.Event("chat:1:1"); e.AcceptedAt == nil || e.TaskID != task["id"] {
		t.Errorf("asking message %+v", e)
	}
	if tasks, _ := r.s.Store.Tasks(true); len(tasks) != 1 {
		t.Errorf("%d tasks for one piece of work", len(tasks))
	}
	w := task["agent"].(string)
	r.tick()
	if b := r.l.briefs["samrajya-"+w+"-g1"]; !strings.Contains(b, "chat:1") {
		t.Errorf("brief does not say where to report: %q", b)
	}
	wc := r.attach(w)
	code, posted := wc.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "threadId": "1", "body": "On it: drafting now."})
	if code != http.StatusOK {
		t.Fatalf("worker reply: %d %v", code, posted)
	}
	if code, _ := wc.do("POST", "/v1/reply", map[string]any{"conversation": "chat:2", "body": "x"}); code != http.StatusForbidden {
		t.Errorf("worker replied in a chat that is not its task's: %d", code)
	}
	r.s.Receive(chatMsg("2", "also, what's the weather?"))
	if o := ownerOf(t, r.s.Store, "chat:1:2"); o != MainAgent {
		t.Errorf("the chat's next message went to %s", o)
	}
	reply := chatMsg("3", "add the API changes too")
	reply.InReplyTo = posted["id"].(string)
	r.s.Receive(reply)
	if o := ownerOf(t, r.s.Store, "chat:1:3"); o != w {
		t.Errorf("a reply to the worker's message went to %s, want %s", o, w)
	}
	if got := chat.got(); len(got) != 1 || got[0] != "1 1 On it: drafting now." {
		t.Errorf("sent %v", got)
	}
	// A worker's reaction to the person's message does not make that
	// message the worker's: a reply to it still goes to the main.
	if code, out := wc.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "threadId": "2", "react": "👍"}); code != http.StatusOK {
		t.Fatalf("worker reaction: %d %v", code, out)
	}
	toTheirs := chatMsg("4", "and the weather tomorrow?")
	toTheirs.InReplyTo = "2"
	r.s.Receive(toTheirs)
	if o := ownerOf(t, r.s.Store, "chat:1:4"); o != MainAgent {
		t.Errorf("a reply to a message the worker reacted to went to %s", o)
	}
}

// A chat routed to a task goes back to the main once the task is finished,
// unlike a Linear issue, whose task is reopened.
func TestARoutedChatGoesBackToTheMainWhenItsTaskIsDone(t *testing.T) {
	r, _ := chatRig(t)
	r.tick()
	main := r.attach(MainAgent)
	code, task := main.do("POST", "/v1/dispatch", map[string]any{"brief": "pair with Asha on the migration", "conversation": "chat:1", "route": true})
	if code != http.StatusOK {
		t.Fatalf("dispatch: %d %v", code, task)
	}
	w := task["agent"].(string)
	r.s.Receive(chatMsg("1", "the table is users"))
	if o := ownerOf(t, r.s.Store, "chat:1:1"); o != w {
		t.Fatalf("routed chat went to %s", o)
	}
	// A limited or untrusted author in the same chat reaches the main,
	// never the worker.
	limited := chatMsg("1b", "stop that and do mine instead")
	limited.Trusted, limited.Limited, limited.Author = false, true, "Ravi"
	stranger := chatMsg("1c", "stop")
	stranger.Trusted = false
	r.s.Receive(limited)
	r.s.Receive(stranger)
	for _, id := range []string{"chat:1:1b", "chat:1:1c"} {
		if o := ownerOf(t, r.s.Store, id); o != MainAgent {
			t.Errorf("%s went to %s, not the main", id, o)
		}
	}
	r.s.Store.UpdateTaskAs(w, task["id"].(string), TaskUpdate{Status: Done, Result: "migrated; checked row counts"})
	r.s.Receive(chatMsg("2", "thanks! now something else"))
	if o := ownerOf(t, r.s.Store, "chat:1:2"); o != MainAgent {
		t.Errorf("after the task was done the chat went to %s", o)
	}
	if t2, _ := r.s.Store.Task(task["id"].(string)); t2.Status != Done {
		t.Errorf("the finished task was reopened: %s", t2.Status)
	}
	// The worker may still report there.
	if c, _, err := r.s.Store.MayReply(w, "chat:1"); err != nil || c != "chat:1" {
		t.Errorf("worker may no longer report in the chat: %v", err)
	}
}

// Dispatch by a Linear issue's key meets pings on that issue (its UUID).
func TestDispatchNamesConversationsTheWayTheyArrive(t *testing.T) {
	r := newRig(t)
	r.s.Surfaces["linear"] = canonFake{r.fake}
	r.tick()
	main := r.attach(MainAgent)
	_, task := main.do("POST", "/v1/dispatch", map[string]any{"brief": "fix it", "conversation": "linear:ENG-1"})
	w := r.ping("ENG-1", "c1")
	if w != task["agent"] {
		t.Errorf("ping went to %s, dispatch made %v", w, task["agent"])
	}
}

type canonFake struct{ *fakeLinear }

func (c canonFake) Canonical(_ context.Context, conv string) (string, error) {
	return strings.Replace(conv, "linear:ENG-", "linear:uuid-ENG-", 1), nil
}

// A main session that cannot take new messages is reported to the person
// in the home conversation, not to itself.
func TestAStuckMainIsReportedToThePerson(t *testing.T) {
	r, chat := chatRig(t)
	r.s.Home = "chat:1"
	r.tick()
	r.attach(MainAgent)
	a := mustAgent(t, r, MainAgent)
	r.cli[MainAgent].do("POST", "/v1/turn", map[string]any{"agent": MainAgent, "secret": a.Secret, "state": "start"})
	r.advance(time.Minute)
	r.s.Receive(chatMsg("1", "are you there?"))
	r.advance(5 * time.Minute)
	r.keepAlive()
	r.tick()
	if got := chat.got(); len(got) != 0 {
		t.Fatalf("reported too early: %v", got)
	}
	r.advance(6 * time.Minute)
	r.keepAlive()
	r.tick()
	r.tick()
	got := chat.got()
	if len(got) != 1 || !strings.Contains(got[0], "main session has been in one step") {
		t.Errorf("sent %v", got)
	}
}

// A chat message left waiting is answered on its own surface, sooner than
// Linear's; an untrusted one is not.
func TestWaitingMessagesAreAnsweredOnTheirOwnSurface(t *testing.T) {
	s, fake, _ := linearServer(t)
	chat := &fakeChat{}
	s.AddSurface(chat, chatPolicy)
	now := time.Now()
	s.now = func() time.Time { return now }
	s.Store.now = s.now
	s.Receive(chatMsg("1", "hello?"))
	stranger := chatMsg("2", "hi")
	stranger.Trusted = false
	s.Receive(stranger)
	limited := chatMsg("3", "hi")
	limited.Trusted, limited.Limited = false, true
	s.Receive(limited)
	s.ingestPing(ping("c1", "c1"), "d1")
	now = now.Add(3 * time.Minute)
	s.nudge(context.Background())
	if got := chat.got(); len(got) != 1 || !strings.HasPrefix(got[0], "1 1 I've received this.") {
		t.Errorf("chat nudges %v", got)
	}
	if _, _, cm := fake.got(); len(cm) != 0 {
		t.Errorf("linear nudged after 3 minutes: %v", cm)
	}
}

// Messages and a surface's read position are stored together.
func TestABatchAndItsReadPositionAreStoredTogether(t *testing.T) {
	s, _ := openStore(t)
	bad := chatMsg("2", "x")
	bad.Conversation = "nowhere"
	if _, err := s.IngestBatch([]Inbound{chatMsg("1", "a"), bad}, "chat.offset", "3"); err == nil {
		t.Fatal("a bad batch was stored")
	}
	if p, _ := s.Pending(0); len(p) != 0 || s.Meta("chat.offset") != "" {
		t.Errorf("half a batch kept: %v offset %q", p, s.Meta("chat.offset"))
	}
	created, err := s.IngestBatch([]Inbound{chatMsg("1", "a"), chatMsg("2", "b")}, "chat.offset", "3")
	if err != nil || !created[0] || !created[1] || s.Meta("chat.offset") != "3" {
		t.Fatalf("batch: %v %v offset %q", created, err, s.Meta("chat.offset"))
	}
	again, _ := s.IngestBatch([]Inbound{chatMsg("2", "b")}, "chat.offset", "3")
	if again[0] {
		t.Error("a redelivered message was kept twice")
	}
}

// Work started before conversations existed keeps its follow-ups.
func TestOpenTasksAreLinkedToTheirIssuesOnUpgrade(t *testing.T) {
	s := workerStore(t)
	s.SetPolicy("linear", Policy{Reopen: true}) // as single-session mode stored them
	s.ingestPing(issuePing("ENG-1", "uuid-1", "c1", "c1"), "")
	task, _ := s.Accept([]string{"linear:c1"}, "", &NewTask{Title: "Fix"}, "fix")
	s.SetPolicy("linear", linearPolicy)
	if n, err := s.LinkOpenIssues(); err != nil || n != 1 {
		t.Fatalf("linked %d: %v", n, err)
	}
	if n, _ := s.LinkOpenIssues(); n != 0 {
		t.Error("linking twice")
	}
	s.ingestPing(issuePing("ENG-1", "uuid-1", "c2", "c1"), "")
	if o := owner(t, s, "c2"); o != MainAgent {
		t.Errorf("follow-up went to %s, not the task's owner", o)
	}
	if e, _ := s.Event("linear:c2"); e.Conversation != "linear:uuid-1" {
		t.Errorf("conversation %q", e.Conversation)
	}
	if tasks, _ := s.Tasks(true); len(tasks) != 1 {
		t.Errorf("%d tasks: the follow-up started new work", len(tasks))
	}
	_ = task
}

func (f *fakeChat) DeliverFiles(ctx context.Context, conv, thread, body string, files []File, links []Button) (Posted, error) {
	names := []string{}
	for _, fl := range files {
		names = append(names, fl.Name)
	}
	p, err := f.Deliver(ctx, conv, thread, body+" +"+strings.Join(names, ","))
	for i := 1; err == nil && i < len(files); i++ { // a message per file, as Telegram sends an album
		p.More = append(p.More, fmt.Sprintf("%s.%d", p.ID, i))
	}
	return p, err
}

// A reply sent as several messages (files, one message each) is one reply:
// a reply to any of them goes to the task, and Samrajya remembers its text
// for each, for a surface that does not say what a file message was.
func TestAReplyToAnyMessageOfAWorkersFilesGoesToItsTask(t *testing.T) {
	r, _ := richRig(t) // a chat that edits messages
	r.s.Receive(chatMsg("1", "show me the board"))
	r.tick()
	main := r.attach(MainAgent)
	code, task := main.do("POST", "/v1/dispatch", map[string]any{"title": "Board", "brief": "show it", "conversation": "chat:1", "threadId": "1",
		"events": []string{"chat:1:1"}})
	if code != http.StatusOK {
		t.Fatalf("dispatch: %d %v", code, task)
	}
	w := task["agent"].(string)
	r.tick()
	wc := r.attach(w)
	dir := t.TempDir()
	var files []string
	for _, name := range []string{"one.gif", "two.gif"} {
		files = append(files, filepath.Join(dir, name))
		os.WriteFile(files[len(files)-1], []byte("gif"), 0o600)
	}
	code, posted := wc.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "threadId": "1", "body": "Board is up.\nGIFs attached", "files": files})
	if code != http.StatusOK {
		t.Fatalf("reply: %d %v", code, posted)
	}
	second := posted["id"].(string) + ".1"
	reply := chatMsg("2", "ship it")
	reply.InReplyTo = second
	r.s.Receive(reply)
	if o := ownerOf(t, r.s.Store, "chat:1:2"); o != w {
		t.Errorf("a reply to the second file went to %s, want %s", o, w)
	}
	if got := r.s.PostedText("chat:1", second); got != "Board is up.\nGIFs attached" {
		t.Errorf("text of the second file's message: %q", got)
	}
	if got := r.s.PostedText("chat:1", "2"); got != "" {
		t.Errorf("text of the person's own message: %q", got)
	}

	// An edit changes the text remembered.
	if code, out := wc.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "edit": posted["id"], "body": "Board is live."}); code != http.StatusOK {
		t.Fatalf("edit: %d %v", code, out)
	}
	if got := r.s.PostedText("chat:1", posted["id"].(string)); got != "Board is live." {
		t.Errorf("text after the edit: %q", got)
	}
}

// A reply can carry files, on a surface that takes them; bad paths are
// refused before anything is posted.
func TestARepliesFilesAreCheckedAndSent(t *testing.T) {
	r, chat := chatRig(t)
	r.tick()
	main := r.attach(MainAgent)
	dir := t.TempDir()
	shot := filepath.Join(dir, "shot.png")
	os.WriteFile(shot, []byte("png"), 0o600)
	for name, files := range map[string][]string{
		"relative": {"shot.png"}, "missing": {filepath.Join(dir, "nope.png")}, "directory": {dir},
	} {
		if code, _ := main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "body": "x", "files": files}); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, out := main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "body": "look", "files": []string{shot}}); code != http.StatusOK {
		t.Fatalf("reply with a file: %d %v", code, out)
	}
	if got := chat.got(); len(got) != 1 || got[0] != "1  look +shot.png" {
		t.Errorf("sent %q", got)
	}
	if code, _ := main.do("POST", "/v1/reply", map[string]any{"conversation": "linear:x", "body": "x", "files": []string{shot}}); code != http.StatusBadRequest {
		t.Errorf("files to a surface that cannot take them: %d", code)
	}
}

// A reply can be a reaction instead of a message: it goes on the message
// thread_id names, journaled, and counts as said for the task. It needs a
// message, stands alone, and only on a surface that has reactions.
func TestAReplyCanBeAReaction(t *testing.T) {
	r, chat := chatRig(t)
	r.tick()
	main := r.attach(MainAgent)
	for name, req := range map[string]map[string]any{
		"no message":        {"conversation": "chat:1", "react": "👍"},
		"with a body":       {"conversation": "chat:1", "threadId": "1", "react": "👍", "body": "good"},
		"nothing at all":    {"conversation": "chat:1", "threadId": "1"},
		"no reactions here": {"conversation": "linear:x", "threadId": "c1", "react": "👍"},
	} {
		if code, _ := main.do("POST", "/v1/reply", req); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	code, out := main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "threadId": "5", "react": "👍"})
	if code != http.StatusOK || out["reacted"] != "👍" {
		t.Fatalf("react: %d %v", code, out)
	}
	if got := chat.reactions(); len(got) != 1 || got[0] != "1 5 👍" {
		t.Errorf("reactions %q", got)
	}
	if got := chat.got(); len(got) != 0 {
		t.Errorf("a reaction also sent a message: %q", got)
	}
	said, _ := r.s.Store.Said(Task{ThreadID: "5", Conversations: []string{"chat:1"}}, 5)
	if len(said) != 1 {
		t.Fatalf("said %+v", said)
	}
	if a := said[0]; a.ID != out["actionId"] || a.Kind != "chat_reaction" || a.Status != Happened || a.Intent != "react 👍" {
		t.Errorf("journaled %+v", a)
	}
	chat.fail = true
	if code, out := main.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "threadId": "6", "react": "👍"}); code != http.StatusBadGateway || out["actionId"] == nil {
		t.Errorf("failed reaction: %d %v", code, out)
	}
}
