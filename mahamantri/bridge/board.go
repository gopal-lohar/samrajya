package bridge

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The board is one message in the Home conversation that always says where
// things stand: what needs the person, what is being worked on, what waits
// and what got done today. Samrajya writes it from its own task list, not a
// session, so it stays true while sessions are busy or down; it edits the
// same message whenever that changes, and the surface pins it.

// Boarder is a surface that can keep a board: post text as a pinned
// message, or edit the one it posted before (message, its id). It returns
// the id of the message now showing it.
type Boarder interface {
	ShowBoard(ctx context.Context, conv, message, text string) (string, error)
}

const (
	boardMessageKey = "board.message"
	boardTextKey    = "board.text"
	// boardItems is how many lines a section shows before "+N more".
	boardItems = 10
)

// showBoard brings the board up to date, if the Home conversation's surface
// keeps one and something on it changed.
func (s *Server) showBoard(ctx context.Context) {
	if s.Home == "" {
		return
	}
	sf, err := s.surface(s.Home)
	if err != nil {
		return
	}
	bd, ok := sf.(Boarder)
	if !ok {
		return
	}
	body, err := s.boardBody()
	if err != nil {
		s.Logger.Printf("bridge: board: %v", err)
		return
	}
	msg := s.Store.Meta(boardMessageKey)
	if msg != "" && s.Store.Meta(boardTextKey) == body {
		return
	}
	text := "Status · " + s.now().Format("15:04 MST") + "\n\n" + body
	id, err := bd.ShowBoard(ctx, s.Home, msg, text)
	if err != nil {
		s.Logger.Printf("%s: could not update the board: %v", sf.Name(), err)
		return
	}
	s.Store.SetMeta(boardMessageKey, id)
	s.Store.SetMeta(boardTextKey, body)
}

// boardBody is the board without its time: what it says changes only when
// this does.
func (s *Server) boardBody() (string, error) {
	tasks, err := s.Store.Tasks(true)
	if err != nil {
		return "", err
	}
	approvals, err := s.Store.Approvals(false)
	if err != nil {
		return "", err
	}
	now := s.now()
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())

	var needs, working, waiting, done []string
	for _, a := range approvals {
		if a.Status == Asked {
			needs = append(needs, a.ID+": "+describeKind(a)+" - tap Approve or Refuse on it")
		}
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].UpdatedAt.After(tasks[j].UpdatedAt) })
	for _, t := range tasks {
		line := t.ID + " " + oneLine(t.Title, 70)
		if l := boardLink(t.Links); l != "" {
			line += " · " + l
		}
		switch t.Status {
		case Blocked, WaitingApproval:
			if t.NextAction != "" {
				line += "\n   " + oneLine(t.NextAction, 100)
			}
			needs = append(needs, line)
		case Working:
			working = append(working, line)
		case Queued, Paused:
			if t.Status == Paused {
				line += " (paused)"
			}
			waiting = append(waiting, line)
		case Done:
			if !t.UpdatedAt.Before(today) {
				done = append(done, line)
			}
		}
	}

	var b strings.Builder
	if st := s.currentStatus(); st.Label != "" {
		b.WriteString(st.Emoji + " " + st.Label + "\n\n")
	}
	section := func(head string, lines []string) {
		if len(lines) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s (%d)\n", head, len(lines))
		for i, l := range lines {
			if i == boardItems {
				fmt.Fprintf(&b, "• +%d more\n", len(lines)-boardItems)
				break
			}
			b.WriteString("• " + l + "\n")
		}
		b.WriteString("\n")
	}
	section("Needs you", needs)
	section("Working", working)
	section("Waiting to start", waiting)
	section("Done today", done)
	if b.Len() == 0 {
		b.WriteString("Nothing open.\n")
	}
	return strings.TrimSpace(b.String()), nil
}

// boardLink is the link a task line shows: its PR if it has one, else its
// first web link.
func boardLink(links []string) string {
	first := ""
	for _, l := range links {
		if !strings.HasPrefix(l, "http") {
			continue
		}
		if strings.Contains(l, "/pull/") {
			return l
		}
		if first == "" {
			first = l
		}
	}
	return first
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}
