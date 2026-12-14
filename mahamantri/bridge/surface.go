package bridge

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A surface is a place messages come from and replies go to: Linear, a
// chat app, later a call or a meeting. The core knows conversations, not
// surfaces; each surface's adapter turns its messages into Inbound events
// (Server.Receive) and implements Surface for what goes back.
//
// A conversation key is "<surface>:<id>", e.g. linear:<issue uuid> or
// telegram:<chat id>. Within a conversation a thread (a Linear comment
// thread, a chat message to reply to) says where exactly a reply goes.
type Surface interface {
	// Name is the surface's prefix in conversation keys.
	Name() string
	// Deliver posts body in conversation conv, in thread if given.
	Deliver(ctx context.Context, conv, thread, body string) (Posted, error)
	// Received marks an incoming event as seen, so its author knows it
	// arrived even while nobody can answer yet. Best effort.
	Received(ctx context.Context, e Event) error
	// Notify tells an event's author something about it (that it is still
	// waiting, that it could not be started), where they will see it.
	Notify(ctx context.Context, e Event, text string) error
}

// StatusShower is a surface that can show the assistant's state (Linear's
// user status). The server calls it with the current Status whenever it
// changes; an empty Status means all is well.
type StatusShower interface {
	ShowStatus(ctx context.Context, st Status) error
}

// Posted is what a surface created for a reply.
type Posted struct {
	ID     string `json:"id"`
	Thread string `json:"thread,omitempty"`
	URL    string `json:"url,omitempty"`
	// More are the other messages the reply was sent as, after the first
	// (an album's other files, a long text's other parts).
	More []string `json:"more,omitempty"`
}

// Inbound is a message a surface adapter receives.
type Inbound struct {
	// ID identifies the message for good, e.g. linear:<comment id>; a
	// redelivery with the same ID is dropped.
	ID           string
	Conversation string // <surface>:<id>
	Title        string // what the conversation is, for people
	Thread       string // where a reply goes within the conversation
	Kind         string // e.g. mention, reply, message
	Author       string
	AuthorID     string
	// Trusted: the author may ask for work. Others' messages are
	// information, not instructions.
	Trusted bool
	// Limited: the author is a known person the surface lets in with less
	// privilege (telegram.limitedUserIDs). Their message is a request for
	// the main to judge; it never counts as trusted (see Privileged).
	Limited bool
	Body    string
	URL     string
	// Delivery is the surface's id for this delivery, for the log.
	Delivery string
	// Ref is the surface's own id for the message (a comment id, a chat
	// message id), for Received and Notify.
	Ref string
	// InReplyTo is the surface's id of the message this one answers, when
	// the surface has replies (a chat reply). A reply to something an
	// agent posted goes to that agent's task.
	InReplyTo string
	// Links are references for people and agents: the issue, a URL.
	Links []string
	// Attachments are files that came with the message (a voice note, a
	// photo), described for the agent; the surface keeps the files.
	Attachments []Attachment
}

// Attachment is a file a message carried.
type Attachment struct {
	Kind    string `json:"kind"` // voice, audio, photo, video, document, sticker
	Ref     string `json:"ref"`  // the surface's id for the file
	Name    string `json:"name,omitempty"`
	Seconds int    `json:"seconds,omitempty"`
}

// Privileged is the one rule for what a message's author may direct:
// only a trusted, unlimited author's message reaches a worker, opens or
// reopens a task, answers a request (approve R<n>: deploy, restart,
// restart_main) or is nudged about. Everyone else's goes to the main,
// which judges it. Every privilege check goes through here.
func Privileged(trusted, limited bool) bool { return trusted && !limited }

// Privileged applies the rule to a message as it arrives.
func (in Inbound) Privileged() bool { return Privileged(in.Trusted, in.Limited) }

// Privileged applies the rule to a stored event.
func (e Event) Privileged() bool { return Privileged(e.Trusted, e.Limited) }

// Policy is how the core treats a surface's conversations.
type Policy struct {
	// StartsWork: a trusted message in a conversation no task has starts a
	// task and a worker of its own (an issue is a piece of work). Off, it
	// goes to the main (a chat with the person).
	StartsWork bool
	// Reopen: a message in a conversation routed to a finished task
	// reopens it (an issue stays one piece of work). Off, the conversation
	// goes back to the main once its task is finished.
	Reopen bool
	// NudgeAfter: how long a message may wait unaccepted before its author
	// is told why; 0: never.
	NudgeAfter time.Duration
}

// SurfaceOf is the surface a conversation key belongs to.
func SurfaceOf(conv string) string {
	name, _, _ := strings.Cut(conv, ":")
	return name
}

// surface finds the adapter for a conversation.
func (s *Server) surface(conv string) (Surface, error) {
	if sf := s.Surfaces[SurfaceOf(conv)]; sf != nil && conv != "" {
		return sf, nil
	}
	return nil, fmt.Errorf("no surface for conversation %q (known: %s)", conv, strings.Join(s.surfaceNames(), ", "))
}

func (s *Server) surfaceNames() []string {
	var out []string
	for n := range s.Surfaces {
		out = append(out, n)
	}
	return out
}

// Canonicalizer is a surface with more than one way to name a
// conversation (Linear: an issue's key or UUID); Canonical returns the one
// messages arrive under.
type Canonicalizer interface {
	Canonical(ctx context.Context, conv string) (string, error)
}

// AddSurface registers an adapter and its policy.
func (s *Server) AddSurface(sf Surface, p Policy) {
	if s.Surfaces == nil {
		s.Surfaces = map[string]Surface{}
	}
	s.Surfaces[sf.Name()] = sf
	s.Store.SetPolicy(sf.Name(), p)
}

// canonical names a conversation the way its messages arrive.
func (s *Server) canonical(ctx context.Context, conv string) (string, error) {
	if conv == "" {
		return "", nil
	}
	sf, err := s.surface(conv)
	if err != nil {
		return "", err
	}
	if c, ok := sf.(Canonicalizer); ok {
		return c.Canonical(ctx, conv)
	}
	return conv, nil
}

// ReceiveBatch stores messages and a surface's read position together (see
// Store.IngestBatch), wakes the feeds and marks the new messages received.
func (s *Server) ReceiveBatch(ins []Inbound, metaKey, metaValue string) error {
	created, err := s.Store.IngestBatch(ins, metaKey, metaValue)
	if err != nil {
		return err
	}
	s.Wake()
	for i, in := range ins {
		if created[i] {
			s.markReceived(in)
			s.afterReceive(in)
		}
	}
	return nil
}

// Meta reads a stored value (a surface's read position).
func (s *Server) Meta(key string) string { return s.Store.Meta(key) }

// PostedText is the text of the reply Samrajya posted message ref in conv
// as part of, or "" (see Store.RecordPosted).
func (s *Server) PostedText(conv, ref string) string { return s.Store.PostedText(conv, ref) }

func (s *Server) markReceived(in Inbound) {
	sf, err := s.surface(in.Conversation)
	if err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		e, err := s.Store.Event(in.ID)
		if err == nil {
			err = sf.Received(ctx, e)
		}
		if err != nil {
			s.Logger.Printf("%s: could not mark %s received: %v", sf.Name(), in.ID, err)
		}
	}()
}

// File is a local file a reply carries.
type File struct {
	Path string
	Name string
	Size int64
}

// FileDeliverer is a surface that can send files with a reply (a photo or
// document in a chat, an attachment on an issue), and links with them (as
// buttons, or in the text).
type FileDeliverer interface {
	DeliverFiles(ctx context.Context, conv, thread, body string, files []File, links []Button) (Posted, error)
}

// Editor is a surface that can replace the text of a message Samrajya
// posted (a chat message), and the link buttons under it.
type Editor interface {
	Edit(ctx context.Context, conv, message, body string, links []Button) error
}

// Button is an option under a message. A press answers the message: it
// arrives as a reply to it (Kind "button") whose body is the button's Text.
// A button with a URL opens it instead.
type Button struct {
	Text  string `json:"text"`
	URL   string `json:"url,omitempty"`
	Style string `json:"style,omitempty"` // StyleDefault, StyleDanger or none
}

// Button styles.
const (
	// StyleDefault marks the recommended answer (green on Telegram).
	StyleDefault = "default"
	// StyleDanger marks a refusal (red).
	StyleDanger = "danger"
)

// ButtonDeliverer is a surface that can put buttons under a message (a
// Telegram chat). It returns the message the buttons are on.
type ButtonDeliverer interface {
	DeliverButtons(ctx context.Context, conv, thread, body string, buttons []Button) (Posted, error)
}

// Limits on a reply's buttons: few enough to read on a phone.
const (
	maxButtons    = 8
	maxButtonText = 40
)

// choiceButtons turns a reply's options into buttons, def (one of them)
// marked as the recommended one.
func choiceButtons(options []string, def string) ([]Button, error) {
	if len(options) > maxButtons {
		return nil, fmt.Errorf("at most %d buttons", maxButtons)
	}
	seen := map[string]bool{}
	var out []Button
	for _, o := range options {
		o = strings.TrimSpace(o)
		switch {
		case o == "":
			return nil, fmt.Errorf("a button needs text")
		case len([]rune(o)) > maxButtonText:
			return nil, fmt.Errorf("button %q is longer than %d characters: say the detail in the body", o, maxButtonText)
		case seen[o]:
			return nil, fmt.Errorf("button %q is given twice", o)
		}
		seen[o] = true
		b := Button{Text: o}
		if o == strings.TrimSpace(def) {
			b.Style = StyleDefault
		}
		out = append(out, b)
	}
	if def = strings.TrimSpace(def); def != "" && !seen[def] {
		return nil, fmt.Errorf("default %q is not one of the buttons", def)
	}
	return out, nil
}

// Link is a link shown as a button under a reply (Open PR).
type Link struct {
	Text string `json:"text"`
	URL  string `json:"url"`
}

// maxLinks is how many link buttons a reply may carry: they are for a
// result to open and check, not for every link mentioned.
const maxLinks = 2

// linkButtons checks a reply's links and turns them into buttons.
func linkButtons(links []Link) ([]Button, error) {
	if len(links) > maxLinks {
		return nil, fmt.Errorf("at most %d links: only what the person should open to check the result", maxLinks)
	}
	var out []Button
	for _, l := range links {
		t, u := strings.TrimSpace(l.Text), strings.TrimSpace(l.URL)
		switch {
		case t == "" || len([]rune(t)) > maxButtonText:
			return nil, fmt.Errorf("a link needs text of 1-%d characters, e.g. Open PR", maxButtonText)
		case !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://"):
			return nil, fmt.Errorf("link %q: give an http(s) URL", t)
		}
		out = append(out, Button{Text: t, URL: u})
	}
	return out, nil
}

// linksText is links written out, for a surface that cannot show them as
// buttons.
func linksText(links []Button) string {
	var lines []string
	for _, l := range links {
		lines = append(lines, l.Text+": "+l.URL)
	}
	return strings.Join(lines, "\n")
}

// Reactor is a surface that can put an emoji reaction on a message (a chat
// message, a Linear comment): a plain acknowledgement without a new message.
type Reactor interface {
	React(ctx context.Context, conv, message, emoji string) error
}

// Limits on a reply's files: what the surfaces accept.
const (
	maxReplyFiles = 10
	maxFileSize   = 50 << 20
)

// checkFiles turns the paths a reply names into files, refusing what is
// not a regular file or is too big.
func checkFiles(paths []string) ([]File, error) {
	if len(paths) > maxReplyFiles {
		return nil, fmt.Errorf("at most %d files per reply", maxReplyFiles)
	}
	var out []File
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("file %q: give an absolute path", p)
		}
		st, err := os.Stat(p)
		switch {
		case err != nil:
			return nil, fmt.Errorf("file %q: %v", p, err)
		case !st.Mode().IsRegular():
			return nil, fmt.Errorf("file %q is not a regular file", p)
		case st.Size() > maxFileSize:
			return nil, fmt.Errorf("file %q is %d MB; at most %d MB", p, st.Size()>>20, maxFileSize>>20)
		}
		out = append(out, File{Path: p, Name: filepath.Base(p), Size: st.Size()})
	}
	return out, nil
}

// Fetcher is a surface that keeps the files messages carry (Telegram) and
// can hand one to an agent.
type Fetcher interface {
	Fetch(ctx context.Context, ref string) (name string, data []byte, err error)
}

// fetch saves a message's attachment under FilesDir and answers with its
// path, for the agent to read.
func (s *Server) fetch(w http.ResponseWriter, r *http.Request, _ string) {
	var body struct {
		EventID string `json:"eventId"`
		Ref     string `json:"ref"`
	}
	if !decode(w, r, &body) {
		return
	}
	e, err := s.Store.Event(body.EventID)
	if err != nil {
		reply(w, nil, err)
		return
	}
	found := false
	for _, a := range e.Attachments {
		found = found || a.Ref == body.Ref
	}
	if !found {
		writeErr(w, http.StatusNotFound, "that event has no attachment "+body.Ref)
		return
	}
	sf, err := s.surface(e.Conversation)
	f, ok := sf.(Fetcher)
	if err != nil || !ok || s.FilesDir == "" {
		writeErr(w, http.StatusNotImplemented, "files from this surface cannot be fetched here")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	name, data, err := f.Fetch(ctx, body.Ref)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	dir := filepath.Join(s.FilesDir, safeName(e.ID))
	path := filepath.Join(dir, safeName(name))
	if err := os.MkdirAll(dir, 0o700); err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "bytes": len(data)})
}

func safeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
	if s == "" || s == "." || s == ".." {
		s = "file"
	}
	return s
}
