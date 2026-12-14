package bridge

import (
	"context"
	"strings"
	"testing"
	"time"
)

// /status, /waiting and /prs are answered from the task list; nothing is
// handed to a session.
func TestMenuCommandsAnswerFromTheTaskList(t *testing.T) {
	r, _ := chatRig(t)
	s := r.s
	mk := func(title, status, next string, links ...string) Task {
		task, err := s.Store.CreateTask(NewTask{Title: title, Links: links})
		if err != nil {
			t.Fatal(err)
		}
		u := TaskUpdate{Status: status, NextAction: next}
		if status == Done {
			u.Result = "merged https://github.com/acme/app/pull/12"
		}
		task, err = s.Store.UpdateTask(task.ID, u)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	mk("Tidy settings", Working, "")
	mk("Gift letter fix", WaitingApproval, "Review PR 31", "https://github.com/acme/app/pull/31")
	mk("Release notes", Done, "")
	mk("Old idea", Paused, "")
	in := chatMsg("9", "/status")

	st := s.Command(context.Background(), "status", in)
	for _, want := range []string{"**Working** (1)\n- **Tidy settings**", "**Waiting on you** (1)\n- **Gift letter fix**\n  Review PR 31",
		"**Done in the last 24 h** (1)\n- **Release notes**", "**Paused** (1)"} {
		if !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
	if w := s.Command(context.Background(), "waiting", in); w != "**Waiting on you** (1)\n- **Gift letter fix**\n  Review PR 31" {
		t.Errorf("waiting:\n%s", w)
	}
	prs := s.Command(context.Background(), "prs", in)
	for _, want := range []string{"- **Gift letter fix (waiting on you)**\n  https://github.com/acme/app/pull/31", "- **Release notes (done)**\n  https://github.com/acme/app/pull/12"} {
		if !strings.Contains(prs, want) {
			t.Errorf("prs lacks %q:\n%s", want, prs)
		}
	}
	r.advance(4 * 24 * time.Hour)
	if prs := s.Command(context.Background(), "prs", in); strings.Contains(prs, "pull/12") || !strings.Contains(prs, "pull/31") {
		t.Errorf("old finished work listed, or open work dropped:\n%s", prs)
	}
	if p, _ := s.Store.Pending(0); len(p) != 0 {
		t.Errorf("a command left events: %+v", p)
	}
}

// /stop tells every worker in the middle of a task to stop and pause, and
// the main to stop and send the person one message on where each was left.
func TestStopTellsEveryWorkingSessionToStop(t *testing.T) {
	r, _ := chatRig(t)
	r.s.Receive(chatMsg("1", "tidy the settings page"))
	r.tick()
	main := r.attach(MainAgent)
	_, task := main.do("POST", "/v1/dispatch", map[string]any{"title": "Tidy settings", "brief": "do it", "conversation": "chat:1", "threadId": "1",
		"events": []string{"chat:1:1"}})
	w := task["agent"].(string)
	r.tick()
	r.attach(w)

	text := r.s.Command(context.Background(), "stop", chatMsg("2", "/stop"))
	if !strings.Contains(text, "**Stopping** (1)\n- **Tidy settings**") {
		t.Errorf("answer:\n%s", text)
	}
	got := func(agent string) string {
		p, _ := r.s.Store.PendingFor(agent, 0)
		for _, e := range p {
			if e.Kind == "stop" {
				return e.Body
			}
		}
		return ""
	}
	if b := got(w); !strings.Contains(b, "set your task paused") {
		t.Errorf("worker told %q", b)
	}
	if b := got(MainAgent); !strings.Contains(b, "Tidy settings") || !strings.Contains(b, "one short message") {
		t.Errorf("main told %q", b)
	}
}

// A long title or next step is cut at a word, never inside one, and
// Markdown in a title stays text.
func TestCommandItemsCutAtAWord(t *testing.T) {
	if got := oneLine("Telegram formatting for the backend broken flows and more", 40); got != "Telegram formatting for the backend…" {
		t.Errorf("cut %q", got)
	}
	if got := oneLine("Supercalifragilisticexpialidocious-and-more", 20); got != "Supercalifragilisti…" {
		t.Errorf("cut a long word %q", got)
	}
	if got := oneLine("short", 20); got != "short" {
		t.Errorf("short %q", got)
	}
	var b strings.Builder
	section(&b, "Waiting on you", []item{{"Fix *all* the_things", "Review [draft]"}})
	if b.String() != "**Waiting on you** (1)\n- **Fix \\*all\\* the\\_things**\n  Review \\[draft\\]" {
		t.Errorf("section %q", b.String())
	}
}
