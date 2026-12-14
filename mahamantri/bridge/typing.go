package bridge

import (
	"context"
	"time"
)

// Typing. A chat shows "typing…" while a session is answering a person's
// message there: from the moment the message is handed to the session (it
// starts working on it, not when it arrives) until a reply, edit or
// reaction is posted in that chat. It is for messages answered in the
// chat, never for long work, so it also stops when the session's turn
// ends, when the main takes the message into a task (work that spans
// time), and after typingMax whatever happens.

// Typer is a surface that can show the assistant is typing in a
// conversation (Telegram's sendChatAction), for a few seconds per call.
type Typer interface {
	Typing(ctx context.Context, conv string) error
}

var (
	// typingEvery is how often typing is shown again (Telegram shows it
	// for about five seconds).
	typingEvery = 4 * time.Second
	// typingMax is the longest typing is shown for one message.
	typingMax = 2 * time.Minute
)

// typing is "typing…" being shown in one conversation.
type typing struct {
	agent string
	stop  context.CancelFunc
}

// startTyping shows typing in the conversations of events just handed to
// agent's session: messages from people, on surfaces that can show it.
func (s *Server) startTyping(agent string, events []Event) {
	for _, e := range events {
		if e.Source == "samrajya" || e.Conversation == "" || e.AcceptedAt != nil {
			continue
		}
		if e.Kind != "message" && e.Kind != "edit" && e.Kind != "button" {
			continue
		}
		sf, err := s.surface(e.Conversation)
		if err != nil {
			continue
		}
		ty, ok := sf.(Typer)
		if !ok {
			continue
		}
		s.mu.Lock()
		s.init()
		if old := s.typing[e.Conversation]; old != nil {
			old.stop()
		}
		ctx, cancel := context.WithTimeout(context.Background(), typingMax)
		me := &typing{agent: agent, stop: cancel}
		s.typing[e.Conversation] = me
		s.mu.Unlock()
		go s.showTyping(ctx, ty, e.Conversation, me)
	}
}

func (s *Server) showTyping(ctx context.Context, ty Typer, conv string, me *typing) {
	t := time.NewTicker(typingEvery)
	defer t.Stop()
	defer func() {
		s.mu.Lock()
		if s.typing[conv] == me {
			delete(s.typing, conv)
		}
		s.mu.Unlock()
		me.stop()
	}()
	for {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := ty.Typing(cctx, conv)
		cancel()
		if err != nil && ctx.Err() == nil {
			s.Logger.Printf("bridge: showing typing in %s: %v", conv, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// stopTyping stops typing in a conversation (something was posted there).
func (s *Server) stopTyping(conv string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ty := s.typing[conv]; ty != nil {
		ty.stop()
		delete(s.typing, conv)
	}
}

// stopTypingFor stops the typing shown for agent's messages (its turn
// ended).
func (s *Server) stopTypingFor(agent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conv, ty := range s.typing {
		if ty.agent == agent {
			ty.stop()
			delete(s.typing, conv)
		}
	}
}

// typingIn reports whether typing is being shown in conv (for tests).
func (s *Server) typingIn(conv string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.typing[conv] != nil
}
