package bridge

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// buttonChat is a chat that can show buttons and keep a board.
type buttonChat struct {
	*fakeChat
	bmu     sync.Mutex
	buttons [][]Button
	boards  []string // "message|text"
}

func (f *buttonChat) DeliverButtons(ctx context.Context, conv, thread, body string, buttons []Button) (Posted, error) {
	p, err := f.Deliver(ctx, conv, thread, body)
	if err == nil {
		f.bmu.Lock()
		f.buttons = append(f.buttons, buttons)
		f.bmu.Unlock()
	}
	return p, err
}

func (f *buttonChat) ShowBoard(_ context.Context, conv, message, text string) (string, error) {
	f.bmu.Lock()
	defer f.bmu.Unlock()
	f.boards = append(f.boards, message+"|"+text)
	if message == "" {
		message = "b1"
	}
	return message, nil
}

func buttonRig(t *testing.T) (*rig, *buttonChat) {
	r := newRig(t)
	chat := &buttonChat{fakeChat: &fakeChat{}}
	r.s.AddSurface(chat, chatPolicy)
	return r, chat
}

// A reply can offer answers as buttons, the recommended one marked; a
// press comes back as a reply to that message, so it goes to the task that
// asked.
func TestAReplyCanOfferButtonsAndAPressComesBackToTheAsker(t *testing.T) {
	r, chat := buttonRig(t)
	r.s.Receive(chatMsg("1", "tidy the settings page"))
	r.tick()
	main := r.attach(MainAgent)
	_, task := main.do("POST", "/v1/dispatch", map[string]any{"title": "Tidy settings", "brief": "do it", "conversation": "chat:1", "threadId": "1",
		"events": []string{"chat:1:1"}})
	w := task["agent"].(string)
	r.tick()
	wc := r.attach(w)

	for name, req := range map[string]map[string]any{
		"no body":         {"buttons": []string{"Yes", "No"}},
		"default not one": {"body": "Keep it?", "buttons": []string{"Yes", "No"}, "default": "Maybe"},
		"default alone":   {"body": "Keep it?", "default": "Yes"},
		"twice":           {"body": "Keep it?", "buttons": []string{"Yes", "Yes"}},
		"too long":        {"body": "Keep it?", "buttons": []string{strings.Repeat("y", 41)}},
		"with a react":    {"threadId": "1", "react": "👍", "buttons": []string{"Yes"}},
	} {
		if code, _ := wc.do("POST", "/v1/reply", req); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	code, out := wc.do("POST", "/v1/reply", map[string]any{"body": "Keep the old filter?", "buttons": []string{"Remove it", "Keep it"}, "default": "Remove it"})
	if code != http.StatusOK {
		t.Fatalf("reply: %d %v", code, out)
	}
	if len(chat.buttons) != 1 || chat.buttons[0][0] != (Button{Text: "Remove it", Style: StyleDefault}) || chat.buttons[0][1] != (Button{Text: "Keep it"}) {
		t.Fatalf("buttons %+v", chat.buttons)
	}
	asked := out["id"].(string)
	press := chatMsg("p1", "(replying to: Keep the old filter?)\nRemove it")
	press.Kind, press.InReplyTo = "button", asked
	r.s.Receive(press)
	if o := ownerOf(t, r.s.Store, "chat:1:p1"); o != w {
		t.Errorf("the press went to %s, not the worker that asked", o)
	}

	r.s.AddSurface(&fakeChat{}, chatPolicy)
	if code, _ := wc.do("POST", "/v1/reply", map[string]any{"body": "Keep it?", "buttons": []string{"Yes"}}); code != http.StatusBadRequest {
		t.Errorf("buttons on a surface without them: %d", code)
	}
}

// A request is asked with Approve and Refuse buttons; pressing Approve is
// the person's answer, like typing it.
func TestARequestIsApprovedWithItsButton(t *testing.T) {
	r, chat := buttonRig(t)
	up := &fakeUpdater{}
	r.s.SelfUpdate = up
	r.s.Home = "chat:1"
	r.tick()
	main := r.attach(MainAgent)
	if code, out := main.do("POST", "/v1/restart", map[string]any{"kind": "restart", "reason": "pick up the new config"}); code != http.StatusOK {
		t.Fatalf("ask: %d %v", code, out)
	}
	if len(chat.buttons) != 1 || chat.buttons[0][0] != (Button{Text: "Approve R1", Style: StyleDefault}) ||
		chat.buttons[0][1] != (Button{Text: "Refuse R1", Style: StyleDanger}) {
		t.Fatalf("buttons %+v", chat.buttons)
	}
	if got := chat.got(); !strings.Contains(got[0], "Tap Approve") {
		t.Errorf("asked %q", got)
	}
	press := chatMsg("p1", "(replying to: Permission needed: restart Samrajya. pick up the new config)\nApprove R1")
	press.Kind = "button"
	r.s.Receive(press)
	if up.count() != 1 {
		t.Fatalf("not started by the press: %+v", up.started)
	}
}

// The board says what needs the person, what runs, what waits and what got
// done today, and is edited only when that changes.
func TestTheBoardShowsTasksAndChangesOnlyWhenTheyDo(t *testing.T) {
	r, chat := buttonRig(t)
	r.s.Home = "chat:1"
	st := r.s.Store
	mk := func(title, status string, links ...string) {
		tk, err := st.CreateTask(NewTask{Title: title, Links: links})
		if err != nil {
			t.Fatal(err)
		}
		if status != Queued {
			if _, err := st.UpdateTask(tk.ID, TaskUpdate{Status: status, NextAction: "Pick a colour", Result: "ok"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("Fix the login page", Working, "ENG-1", "https://github.com/example/app/pull/7")
	mk("Choose a theme", Blocked)
	mk("Write the guide", Queued)
	mk("Old cleanup", Done)
	r.s.showBoard(context.Background())
	if len(chat.boards) != 1 {
		t.Fatalf("boards %q", chat.boards)
	}
	b := chat.boards[0]
	for _, want := range []string{"|Status · ", "Needs you (1)\n• T2 Choose a theme\n   Pick a colour", "Working (1)\n• T1 Fix the login page · https://github.com/example/app/pull/7",
		"Waiting to start (1)\n• T3 Write the guide", "Done today (1)\n• T4 Old cleanup"} {
		if !strings.Contains(b, want) {
			t.Errorf("board lacks %q:\n%s", want, b)
		}
	}
	r.advance(time.Minute)
	r.s.showBoard(context.Background())
	if len(chat.boards) != 1 {
		t.Errorf("unchanged board edited: %q", chat.boards)
	}
	mk("New thing", Queued)
	r.s.showBoard(context.Background())
	if len(chat.boards) != 2 || !strings.HasPrefix(chat.boards[1], "b1|") || !strings.Contains(chat.boards[1], "Waiting to start (2)") {
		t.Errorf("changed board %q", chat.boards)
	}
}

// An answer to a request goes to the agent that asked, even in a chat a
// worker holds: there it would read as the person's next message.
func TestAnAnswerToARequestGoesToTheAgentThatAsked(t *testing.T) {
	r, _ := buttonRig(t)
	up := &fakeUpdater{}
	r.s.SelfUpdate = up
	r.s.Home = "chat:1"
	r.s.Receive(chatMsg("1", "review the PRs"))
	r.tick()
	main := r.attach(MainAgent)
	_, task := main.do("POST", "/v1/dispatch", map[string]any{"title": "Review", "brief": "do it", "conversation": "chat:1", "threadId": "1",
		"route": true, "events": []string{"chat:1:1"}})
	w := task["agent"].(string)
	r.s.Receive(chatMsg("2", "and the next one"))
	if o := ownerOf(t, r.s.Store, "chat:1:2"); o != w {
		t.Fatalf("the chat is not the worker's: %s", o)
	}
	if code, out := main.do("POST", "/v1/restart", map[string]any{"kind": "restart", "reason": "pick up the new config"}); code != http.StatusOK {
		t.Fatalf("ask: %d %v", code, out)
	}
	press := chatMsg("p1", "(replying to: Permission needed: restart Samrajya.)\nApprove R1")
	press.Kind = "button"
	r.s.Receive(press)
	if up.count() != 1 {
		t.Fatalf("not started: %+v", up.started)
	}
	if o := ownerOf(t, r.s.Store, "chat:1:p1"); o != MainAgent {
		t.Errorf("the answer went to %s, not the main that asked", o)
	}
	typed := chatMsg("3", "approve R2")
	r.s.Receive(typed)
	if o := ownerOf(t, r.s.Store, "chat:1:3"); o != w {
		t.Errorf("an answer to no request went to %s", o)
	}
}
