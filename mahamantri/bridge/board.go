package bridge

import (
	"context"
	"strings"
	"unicode/utf8"
)

// Releases before this one kept a status board: one pinned message in the
// Home conversation, edited as tasks changed. It is gone; what is left is
// taking down the board an older release left behind, once.

// BoardRemover is a surface that can unpin the board message an older
// release posted (message, its id). It returns nil once nothing more can
// be done about it: unpinned, or already gone.
type BoardRemover interface {
	RemoveBoard(ctx context.Context, conv, message string) error
}

// The store keys an older release kept its board under. They are cleared
// once the board is down, so the next start does nothing.
const (
	boardMessageKey = "board.message"
	boardTextKey    = "board.text"
)

// removeBoard unpins the board an older release left, if there is one; it
// tries again on the next tick if the surface cannot be reached.
func (s *Server) removeBoard(ctx context.Context) {
	msg := s.Store.Meta(boardMessageKey)
	if msg == "" || s.Home == "" {
		return
	}
	sf, err := s.surface(s.Home)
	if err != nil {
		return
	}
	if br, ok := sf.(BoardRemover); ok {
		if err := br.RemoveBoard(ctx, s.Home, msg); err != nil {
			s.Logger.Printf("%s: could not unpin the old status board %s: %v", sf.Name(), msg, err)
			return
		}
		s.Logger.Printf("%s: unpinned the old status board %s", sf.Name(), msg)
	}
	s.Store.SetMeta(boardMessageKey, "")
	s.Store.SetMeta(boardTextKey, "")
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	// Cut at the last word boundary that fits, unless that loses more
	// than half; never leave a dangling separator.
	cut := max - 1
	if i := strings.LastIndex(string(r[:cut+1]), " "); i >= 0 && utf8.RuneCountInString(s[:i]) > max/2 {
		cut = utf8.RuneCountInString(s[:i])
	}
	return strings.TrimRight(string(r[:cut]), " ,;:-–—(") + "…"
}
