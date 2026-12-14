package bridge

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Commands are what the person can ask Samrajya itself, from a chat's
// menu (Telegram's /commands). Samrajya answers them at once from its
// store: no session reads them, so they work while every session is busy,
// at its usage limit or down.
var Commands = []struct{ Name, Description string }{
	{"status", "What is running, waiting on you, done today"},
	{"waiting", "What is waiting on you"},
	{"prs", "Pull requests of open and recent work"},
	{"stop", "Stop all work now and say where each piece was left"},
}

// recentDays is how far back /prs looks among finished tasks.
const recentDays = 3

// Command answers a menu command from the person (in, its message): the
// text to send back.
func (s *Server) Command(ctx context.Context, name string, in Inbound) string {
	var text string
	var err error
	switch name {
	case "status":
		text, err = s.statusText()
	case "waiting":
		text, err = s.waitingText()
	case "prs":
		text, err = s.prsText()
	case "stop":
		text, err = s.stopAll()
	default:
		return "I don't know /" + name + "."
	}
	if err != nil {
		s.Logger.Printf("bridge: /%s: %v", name, err)
		return "Could not read the task list: " + err.Error()
	}
	return text
}

// The answers are light Markdown, which a chat surface renders (Telegram:
// bold, • bullets): a bold heading with its count, then one bullet per
// item, its title bold and one short line under it.

// item is one entry of a section: a title and, if it has one, a short
// line under it.
type item struct{ title, detail string }

// section writes heading and its items, or nothing without items.
func section(b *strings.Builder, heading string, items []item) {
	if len(items) == 0 {
		return
	}
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	fmt.Fprintf(b, "**%s** (%d)", heading, len(items))
	for _, it := range items {
		b.WriteString("\n- **" + mdEscape(it.title) + "**")
		switch {
		case strings.HasPrefix(it.detail, "https://"): // a link, whole
			b.WriteString("\n  " + it.detail)
		case it.detail != "":
			b.WriteString("\n  " + mdEscape(it.detail))
		}
	}
}

// mdEscape keeps text from reading as Markdown.
var mdEscape = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "`", "\\`", "~", `\~`, "[", `\[`, "]", `\]`).Replace

// waitsOnPerson: the task cannot move until the person does something.
func waitsOnPerson(t Task) bool { return t.Status == Blocked || t.Status == WaitingApproval }

func taskItem(t Task) item {
	return item{oneLine(t.Title, 60), oneLine(t.NextAction, 90)}
}

// approvalLines are the requests still to be answered.
func (s *Server) approvalLines() ([]item, error) {
	as, err := s.Store.Approvals(false)
	var out []item
	for _, a := range as {
		if a.Status == Asked {
			out = append(out, item{a.ID + ": " + oneLine(describeKind(a), 50), oneLine(a.Reason, 80) + ` - answer "approve ` + a.ID + `"`})
		}
	}
	return out, err
}

func (s *Server) statusText() (string, error) {
	tasks, err := s.Store.Tasks(true)
	if err != nil {
		return "", err
	}
	day := s.now().Add(-24 * time.Hour)
	var working, waiting, queued, done []item
	paused := 0
	for _, t := range tasks {
		switch {
		case t.Status == Working:
			working = append(working, taskItem(t))
		case waitsOnPerson(t):
			waiting = append(waiting, taskItem(t))
		case t.Status == Queued:
			queued = append(queued, item{title: oneLine(t.Title, 60)})
		case t.Status == Paused:
			paused++
		case t.Status == Done && t.UpdatedAt.After(day):
			done = append(done, item{title: oneLine(t.Title, 60)})
		}
	}
	approvals, err := s.approvalLines()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	section(&b, "Working", working)
	section(&b, "Waiting on you", append(approvals, waiting...))
	section(&b, "Queued", queued)
	section(&b, "Done in the last 24 h", done)
	if paused > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "**Paused** (%d)", paused)
	}
	if b.Len() == 0 {
		b.WriteString("Nothing running, nothing waiting on you.")
	}
	// Offline or at the usage limit: said first, since nothing moves.
	if st := s.currentStatus(); st.Label != "" && st.Emoji != "⚠️" {
		return st.Label + "\n\n" + b.String(), nil
	}
	return b.String(), nil
}

func (s *Server) waitingText() (string, error) {
	tasks, err := s.Store.Tasks(false)
	if err != nil {
		return "", err
	}
	lines, err := s.approvalLines()
	if err != nil {
		return "", err
	}
	for _, t := range tasks {
		if waitsOnPerson(t) {
			lines = append(lines, taskItem(t))
		}
	}
	if len(lines) == 0 {
		return "Nothing is waiting on you.", nil
	}
	var b strings.Builder
	section(&b, "Waiting on you", lines)
	return b.String(), nil
}

var prURL = regexp.MustCompile(`https://github\.com/[\w.-]+/[\w.-]+/pull/\d+`)

func (s *Server) prsText() (string, error) {
	tasks, err := s.Store.Tasks(true)
	if err != nil {
		return "", err
	}
	since := s.now().Add(-recentDays * 24 * time.Hour)
	seen := map[string]bool{}
	var lines []item
	for _, t := range tasks {
		if !t.Open() && !(t.Status == Done && t.UpdatedAt.After(since)) {
			continue
		}
		state := "done"
		switch {
		case waitsOnPerson(t):
			state = "waiting on you"
		case t.Open():
			state = t.Status
		}
		text := strings.Join(t.Links, " ") + " " + t.Result + " " + t.Checkpoint + " " + t.NextAction
		for _, u := range prURL.FindAllString(text, -1) {
			if !seen[u] {
				seen[u] = true
				lines = append(lines, item{oneLine(t.Title, 60) + " (" + state + ")", u})
			}
		}
	}
	if len(lines) == 0 {
		return fmt.Sprintf("No pull requests in open work or work done in the last %d days.", recentDays), nil
	}
	var b strings.Builder
	section(&b, "Pull requests", lines)
	return b.String(), nil
}

// stopAll is /stop: every worker in the middle of a task is told to stop
// at once, pause its task and report where it left it; the main is told
// to stop too and to send the person one message on where each was left.
// Sessions are told rather than killed, so each saves where it was.
func (s *Server) stopAll() (string, error) {
	agents, err := s.Store.Agents()
	if err != nil {
		return "", err
	}
	stamp := s.now().UnixNano()
	var stopped []item
	for _, a := range agents {
		if a.ID == MainAgent || a.TaskID == "" || !s.AgentLive(a.ID) {
			continue
		}
		t, err := s.Store.Task(a.TaskID)
		if err != nil || !t.Open() || t.Status == Paused {
			continue
		}
		err = s.NoticeFor(a.ID, fmt.Sprintf("stop-%s-%d", a.ID, stamp), "stop",
			"The person sent /stop: stop what you are doing now. Leave things in a safe state, save a checkpoint and set your task paused (samrajya_update_task), "+
				"report where you left it to the main session (samrajya_report, progress), then end your turn. Do not reply to the person; the main sends one message for all.")
		if err != nil {
			return "", err
		}
		stopped = append(stopped, item{title: oneLine(t.Title, 60)})
	}
	note := "The person sent /stop: stop your own work now."
	if len(stopped) > 0 {
		note += " These workers were told to stop, pause their task and report to you: " + titles(stopped) +
			". Once their reports are in, send the person one short message: where each was left."
	}
	if err := s.NoticeFor(MainAgent, fmt.Sprintf("stop-%s-%d", MainAgent, stamp), "stop", note); err != nil {
		return "", err
	}
	if len(stopped) == 0 {
		return "Stopping. No task was running.", nil
	}
	var b strings.Builder
	section(&b, "Stopping", stopped)
	b.WriteString("\n\nWhere each was left comes next.")
	return b.String(), nil
}

func titles(items []item) string {
	var out []string
	for _, it := range items {
		out = append(out, it.title)
	}
	return strings.Join(out, "; ")
}
