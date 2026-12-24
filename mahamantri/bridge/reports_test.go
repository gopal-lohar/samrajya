package bridge

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// reportRig has the main idle (between turns, its waiter to be started with
// sleep) and one worker attached, on its task.
type reportRig struct {
	*rig
	worker, task string
	c            *client
}

func newReportRig(t *testing.T) *reportRig {
	t.Helper()
	r := &reportRig{rig: newRig(t)}
	r.worker = r.ping("ENG-1", "c1")
	r.tick()
	r.attach(MainAgent)
	r.c = r.attach(r.worker)
	r.task = mustAgent(t, r.rig, r.worker).TaskID
	return r
}

// sleep starts the main's waiter, and returns what it is woken with ("" if
// nothing came).
func (r *reportRig) sleep() func() string {
	r.t.Helper()
	r.advance(20 * time.Second) // its last waiter no longer counts as listening
	main := mustAgent(r.t, r.rig, MainAgent)
	hook := &client{t: r.t, url: r.url, token: "tok"}
	got := make(chan string, 1)
	go func() {
		_, out := hook.do("POST", "/v1/wait", map[string]any{"agent": MainAgent, "secret": main.Secret, "seconds": 1})
		text, _ := out["text"].(string)
		got <- text
	}()
	for i := 0; !r.s.Listening(MainAgent) && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	return func() string { return <-got }
}

func (r *reportRig) post(path string, body map[string]any) {
	r.t.Helper()
	if code, out := r.c.do("POST", path, body); code != http.StatusOK {
		r.t.Fatalf("%s %v: %d %v", path, body, code, out)
	}
}

func (r *reportRig) set(body map[string]any) { r.t.Helper(); r.post("/v1/tasks/"+r.task, body) }

// Found in service: workers reported done, and the main learned of it only
// when it happened to look.
func TestAReportWakesTheSleepingMain(t *testing.T) {
	r := newReportRig(t)
	for _, kind := range []string{ReportDone, ReportBlocked, ReportDecision} {
		woken := r.sleep()
		r.post("/v1/report", map[string]any{"kind": kind, "body": "PR 7 is open"})
		if text := woken(); !strings.Contains(text, r.worker) || !strings.Contains(text, reportSays[kind]) || !strings.Contains(text, "PR 7 is open") {
			t.Errorf("%s woke the main with %q", kind, text)
		}
	}
	woken := r.sleep()
	r.post("/v1/report", map[string]any{"kind": ReportProgress, "body": "halfway"})
	if text := woken(); text != "" {
		t.Errorf("progress woke the main with %q", text)
	}
}

func TestAStatusSetWithoutAReportWakesTheMain(t *testing.T) {
	r := newReportRig(t)
	for _, c := range []struct {
		set  map[string]any
		want string
	}{
		{map[string]any{"status": Working}, ""},
		{map[string]any{"status": WaitingApproval, "nextAction": "merge once Asha agrees"}, "Next action: merge once Asha agrees"},
		{map[string]any{"status": WaitingApproval, "checkpoint": "same status, more notes"}, ""},
		{map[string]any{"status": Blocked, "nextAction": "get a login"}, "Next action: get a login"},
		{map[string]any{"status": Paused}, ""},
		{map[string]any{"status": Done, "result": "fixed; tests pass"}, "Result: fixed; tests pass"},
	} {
		woken := r.sleep()
		r.set(c.set)
		text := woken()
		if c.want == "" && text != "" || !strings.Contains(text, c.want) {
			t.Errorf("%v woke the main with %q, want %q", c.set, text, c.want)
		}
	}
}

// A worker that reports and then sets the status, as they do, wakes the main
// once; a report about something else, or long ago, does not cover a status.
func TestAReportCoversTheStatusSetAfterIt(t *testing.T) {
	r := newReportRig(t)
	pending := func() int {
		p, _ := r.s.Store.PendingFor(MainAgent, 0)
		return len(p)
	}
	report := func(kind string) { r.post("/v1/report", map[string]any{"kind": kind, "body": "x"}) }

	report(ReportDone)
	r.advance(5 * time.Second)
	r.set(map[string]any{"status": WaitingApproval})
	if n := pending(); n != 1 {
		t.Errorf("done, then waiting_approval: %d messages, want 1", n)
	}
	r.set(map[string]any{"status": Working})
	report(ReportDecision)
	r.advance(5 * time.Second)
	r.set(map[string]any{"status": Done, "result": "went with A"})
	if n := pending(); n != 3 {
		t.Errorf("needs_decision, then done: %d messages, want 3", n)
	}
	r.set(map[string]any{"status": Working})
	report(ReportDone)
	r.advance(reportCovers + time.Second)
	r.set(map[string]any{"status": Done})
	if n := pending(); n != 5 {
		t.Errorf("done long after the report: %d messages, want 5", n)
	}
}

// The main's own changes, and the supervisor's, are no news to it.
func TestTheMainIsNotToldOfStatusesItSets(t *testing.T) {
	r := newReportRig(t)
	if _, err := r.s.Store.UpdateTask(r.task, TaskUpdate{Status: Done, Result: "not needed any more"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := r.s.Store.PendingFor(MainAgent, 0); len(p) != 0 {
		t.Errorf("main got %+v", p)
	}
}
