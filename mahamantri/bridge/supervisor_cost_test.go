package bridge

import (
	"fmt"
	"testing"
)

// Found in service: with a few hundred finished workers, every tick read the
// whole inbox once for each of them, which kept most of half a core busy all
// day. A tick's reads must not grow with the agents that are not running.
func TestATickCostsTheSameHoweverManyWorkersHaveFinished(t *testing.T) {
	reads := func(finished int) int {
		r := newRig(t)
		for i := range finished {
			id := fmt.Sprintf("c%d", i)
			w := r.ping("ENG-"+id, id)
			task := mustAgent(t, r, w).TaskID
			if _, err := r.s.Store.AcceptAs(w, []string{"linear:" + id}, task, nil, "fix"); err != nil {
				t.Fatal(err)
			}
			if _, err := r.s.Store.UpdateTask(task, TaskUpdate{Status: Done, Result: "fixed"}); err != nil {
				t.Fatal(err)
			}
		}
		r.tick()
		r.attach(MainAgent)
		before := r.s.Store.db.Stats().TxN
		r.tick()
		if got := r.l.launched(); len(got) != 1 {
			t.Fatalf("launched %v", got)
		}
		return r.s.Store.db.Stats().TxN - before
	}
	few, many := reads(2), reads(30)
	if few != many {
		t.Errorf("a tick reads the store %d times with 2 finished workers and %d times with 30", few, many)
	}
}

// Accepted events are told by their stored bytes; a message that quotes
// those bytes is still pending, and an accepted one never is.
func TestAPendingMessageThatLooksAcceptedIsStillPending(t *testing.T) {
	s, _ := openStore(t)
	for i, body := range []string{`"acceptedAt":"2026-01-02T03:04:05Z"`, `{"acceptedAt":"x"}`, `\"acceptedAt\":\"x`, "plain"} {
		p := issuePing("ENG-1", "uuid-1", fmt.Sprintf("c%d", i), "c0")
		p.Body = body
		s.ingestPing(p, "")
	}
	if p, _ := s.Pending(0); len(p) != 4 {
		t.Fatalf("%d pending, want 4: %+v", len(p), p)
	}
	if _, err := s.Accept([]string{"linear:c0", "linear:c3"}, "", nil, ""); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Pending(0); len(p) != 2 || p[0].ID != "linear:c1" || p[1].ID != "linear:c2" {
		t.Errorf("after accepting two: %+v", p)
	}
}
