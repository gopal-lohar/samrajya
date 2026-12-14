package bridge

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A waiter is handed each event once, wakes when one arrives, and a newer
// waiter replaces an older one.
func TestAWaiterIsHandedEachEventOnce(t *testing.T) {
	r, _ := chatRig(t)
	r.tick()
	main := mustAgent(t, r, MainAgent)
	hook := &client{t: t, url: r.url, token: "tok"}
	wait := func(secs int) map[string]any {
		_, out := hook.do("POST", "/v1/wait", map[string]any{"agent": MainAgent, "secret": main.Secret, "seconds": secs})
		return out
	}
	if code, _ := hook.do("POST", "/v1/wait", map[string]any{"agent": MainAgent, "secret": "stale", "seconds": 0}); code != http.StatusForbidden {
		t.Errorf("stale secret: %d", code)
	}
	if out := wait(0); out["events"] != float64(0) {
		t.Fatalf("nothing waiting: %v", out)
	}
	got := make(chan map[string]any, 1)
	go func() { got <- wait(10) }()
	time.Sleep(100 * time.Millisecond)
	r.s.Receive(chatMsg("1", "hello there"))
	select {
	case out := <-got:
		text, _ := out["text"].(string)
		if out["events"] != float64(1) || !strings.Contains(text, "> hello there") ||
			!strings.Contains(text, "samrajya_accept (event_id chat:1:1)") || !strings.Contains(text, "samrajya_reply in conversation chat:1, thread 1") {
			t.Fatalf("handed %v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter was not woken")
	}
	if a := mustAgent(t, r, MainAgent); !a.InTurn {
		t.Error("a hand-over starts a turn")
	}
	if out := wait(0); out["events"] != float64(0) {
		t.Errorf("handed over twice: %v", out)
	}
	// A newer waiter replaces an older one.
	older := make(chan map[string]any, 1)
	go func() { older <- wait(10) }()
	time.Sleep(100 * time.Millisecond)
	go wait(1)
	select {
	case out := <-older:
		if out["superseded"] != true {
			t.Errorf("older waiter: %v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the older waiter was not replaced")
	}
}

// A session in a turn is handed what waits after a tool call, at once and
// once, without becoming the waiter or restarting its turn.
func TestASessionInATurnIsHandedMessagesAtOnce(t *testing.T) {
	r, _ := chatRig(t)
	r.tick()
	main := mustAgent(t, r, MainAgent)
	hook := &client{t: t, url: r.url, token: "tok"}
	now := func() map[string]any {
		_, out := hook.do("POST", "/v1/wait", map[string]any{"agent": MainAgent, "secret": main.Secret, "now": true})
		return out
	}
	if code, _ := hook.do("POST", "/v1/wait", map[string]any{"agent": MainAgent, "secret": "stale", "now": true}); code != http.StatusForbidden {
		t.Errorf("stale secret: %d", code)
	}
	if out := now(); out["events"] != float64(0) {
		t.Fatalf("nothing waiting: %v", out)
	}
	hook.do("POST", "/v1/turn", map[string]any{"agent": MainAgent, "secret": main.Secret, "state": "start"})
	started := mustAgent(t, r, MainAgent).TurnAt
	r.advance(40 * time.Minute)
	r.s.Receive(chatMsg("1", "stop, wrong branch"))
	out := now()
	if text, _ := out["text"].(string); out["events"] != float64(1) || !strings.Contains(text, "> stop, wrong branch") {
		t.Fatalf("handed %v", out)
	}
	if a := mustAgent(t, r, MainAgent); !a.InTurn || !a.TurnAt.Equal(started) {
		t.Errorf("turn restarted: in %v at %v, started %v", a.InTurn, a.TurnAt, started)
	}
	if out := now(); out["events"] != float64(0) {
		t.Errorf("handed over twice: %v", out)
	}
	r.s.mu.Lock()
	_, waiting := r.s.waiters[MainAgent]
	_, listened := r.s.lastWaiter[MainAgent]
	r.s.mu.Unlock()
	if waiting || listened {
		t.Error("a check from a turn counted as a waiter")
	}
}

// Nobody is told "busy": a session that is up reads the message after its
// next tool call.
func TestNoBusyNoteForASessionThatIsUp(t *testing.T) {
	r, _ := chatRig(t)
	r.tick()
	r.attach(MainAgent)
	r.keepAlive()
	r.s.Receive(chatMsg("1", "hello"))
	pending, err := r.s.Store.PendingFor("", 0)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending %v %v", pending, err)
	}
	if reason, why := r.s.waitReason(pending[0]); reason != "" || why != "" {
		t.Errorf("main up: %q %q", reason, why)
	}
}

// A session that stopped listening is relaunched with what waits for it in
// its brief; one that listens is left alone.
func TestADeafSessionIsRelaunchedWithItsEvents(t *testing.T) {
	r, _ := chatRig(t)
	r.tick()
	r.attach(MainAgent)
	r.s.Receive(chatMsg("1", "are you there?"))
	r.advance(2 * time.Minute)
	r.keepAlive()
	r.s.mu.Lock()
	r.s.lastWaiter[MainAgent] = r.now // listening
	r.s.mu.Unlock()
	r.tick()
	if got := r.l.launched(); len(got) != 1 {
		t.Fatalf("a listening session was relaunched: %v", got)
	}
	r.advance(time.Minute)
	r.keepAlive()
	r.tick() // stops it
	r.tick() // launches it again
	got := r.l.launched()
	if len(got) != 2 || got[1] != "samrajya-main-g2" {
		t.Fatalf("launched %v", got)
	}
	if b := r.l.briefs["samrajya-main-g2"]; !strings.Contains(b, "are you there?") {
		t.Errorf("brief %q", b)
	}
}

// A turn that ends on an error (here, Claude Code logged out) has ended: the
// main is not reported as busy in one step, the person is told what Claude
// Code said, once, and the session is relaunched with what waits for it
// after failedTurnRetry, until a turn ends normally.
func TestATurnThatFailsEndsTheTurnAndIsRetried(t *testing.T) {
	r, chat := chatRig(t)
	r.s.Home = "chat:1"
	r.tick()
	r.attach(MainAgent)
	a := mustAgent(t, r, MainAgent)
	turn := func(secret string, body map[string]any) {
		body["agent"], body["secret"] = MainAgent, secret
		if code, out := r.cli[MainAgent].do("POST", "/v1/turn", body); code != http.StatusOK {
			t.Fatalf("turn %v: %d %v", body, code, out)
		}
	}
	login := "Login reached its time limit · Please run /login"
	turn(a.Secret, map[string]any{"state": "start"})
	turn(a.Secret, map[string]any{"state": "end", "error": "authentication_failed", "message": login})
	if a := mustAgent(t, r, MainAgent); a.InTurn || a.TurnError != login {
		t.Fatalf("after a failed turn: inTurn %v, turnError %q", a.InTurn, a.TurnError)
	}
	got := chat.got()
	if len(got) != 1 || !strings.Contains(got[0], login) {
		t.Fatalf("told the person %v", got)
	}
	r.s.Receive(chatMsg("1", "is there a problem?"))
	for range 4 { // 20 minutes, no waiter
		r.advance(5 * time.Minute)
		r.keepAlive()
		r.tick()
		if l := r.l.launched(); len(l) > 1 {
			break
		}
	}
	for _, m := range chat.got() {
		if strings.Contains(m, "in one step") {
			t.Errorf("a session whose turn failed was reported busy: %q", m)
		}
	}
	r.tick() // launches it again
	l := r.l.launched()
	if len(l) != 2 || !strings.Contains(r.l.briefs[l[1]], "is there a problem?") {
		t.Fatalf("not relaunched with the waiting message: %v", l)
	}
	// The new session fails the same way: not told again.
	r.attach(MainAgent)
	b := mustAgent(t, r, MainAgent)
	turn(b.Secret, map[string]any{"state": "start"})
	turn(b.Secret, map[string]any{"state": "end", "error": "authentication_failed", "message": login})
	if n := len(chat.got()); n != 1 {
		t.Errorf("the same error was told again: %v", chat.got())
	}
	// Fixed: a turn that ends normally clears it.
	turn(b.Secret, map[string]any{"state": "start"})
	turn(b.Secret, map[string]any{"state": "end"})
	if a := mustAgent(t, r, MainAgent); a.TurnError != "" {
		t.Errorf("turnError after a good turn: %q", a.TurnError)
	}
}

// A message handed to a busy worker and never accepted (its hand-over went
// to a subagent the worker started, which kept it to itself) is handed to
// the worker again, marked so, and the main is told once. One accepted is
// left alone.
func TestAMessageHandedOverButNotAcceptedIsHandedOverAgain(t *testing.T) {
	r, _ := chatRig(t)
	r.s.Receive(chatMsg("1", "please review the PRs"))
	r.tick()
	main := r.attach(MainAgent)
	code, task := main.do("POST", "/v1/dispatch", map[string]any{"title": "Review", "brief": "review them", "conversation": "chat:1", "threadId": "1",
		"events": []string{"chat:1:1"}})
	if code != http.StatusOK {
		t.Fatalf("dispatch: %d %v", code, task)
	}
	w := task["agent"].(string)
	r.tick()
	wc := r.attach(w)
	_, posted := wc.do("POST", "/v1/reply", map[string]any{"conversation": "chat:1", "threadId": "1", "body": "Summary: three PRs."})
	worker := mustAgent(t, r, w)
	briefed, _ := r.s.Store.PendingFor(w, 0)
	for _, e := range briefed {
		wc.do("POST", "/v1/accept", map[string]any{"events": []string{e.ID}})
	}
	wc.do("POST", "/v1/turn", map[string]any{"agent": w, "secret": worker.Secret, "state": "start"})
	now := func() map[string]any {
		_, out := wc.do("POST", "/v1/wait", map[string]any{"agent": w, "secret": worker.Secret, "now": true})
		return out
	}
	for i, body := range []string{"fix the major issues too", "and rebase them"} {
		m := chatMsg(fmt.Sprint(2+i), body)
		m.InReplyTo = posted["id"].(string)
		r.s.Receive(m)
	}
	if out := now(); out["events"] != float64(2) {
		t.Fatalf("handed %v", out)
	}
	// The worker accepts the second; the first never reached it.
	if code, out := wc.do("POST", "/v1/accept", map[string]any{"events": []string{"chat:1:3"}, "taskId": task["id"], "nextAction": "review"}); code != http.StatusOK {
		t.Fatalf("accept: %d %v", code, out)
	}
	for range 3 {
		r.advance(2 * time.Minute)
		r.keepAlive()
		r.tick()
	}
	out := now()
	text, _ := out["text"].(string)
	if out["events"] != float64(1) || !strings.Contains(text, "> fix the major issues too") || !strings.Contains(text, "Sent again") ||
		strings.Contains(text, "and rebase them") {
		t.Fatalf("not handed again: %v", out)
	}
	notices := func() (n int) {
		p, _ := r.s.Store.PendingFor(MainAgent, 0)
		for _, e := range p {
			if e.Kind == "resent" && strings.Contains(e.Body, "chat:1:2") && strings.Contains(e.Body, w) {
				n++
			}
		}
		return n
	}
	if n := notices(); n != 1 {
		t.Fatalf("main told %d times", n)
	}
	// Still not accepted: handed again, the main not told again.
	for range 3 {
		r.advance(2 * time.Minute)
		r.keepAlive()
		r.tick()
	}
	if out := now(); out["events"] != float64(1) {
		t.Fatalf("not handed a third time: %v", out)
	}
	if n := notices(); n != 1 {
		t.Errorf("main told %d times", n)
	}
	// Accepted: never again.
	wc.do("POST", "/v1/accept", map[string]any{"events": []string{"chat:1:2"}, "taskId": task["id"], "nextAction": "review"})
	for range 4 {
		r.advance(3 * time.Minute)
		r.keepAlive()
		r.tick()
	}
	if out := now(); out["events"] != float64(0) {
		t.Errorf("an accepted message was handed again: %v", out)
	}
}
