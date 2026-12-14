package telegram

import (
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Sessions write light Markdown. Telegram has no Markdown of its own that
// forgives a stray character, so every text the bot sends goes through
// format: the Markdown Telegram can show becomes its HTML (parse_mode
// HTML), everything else is escaped, and what it cannot show degrades to
// readable text:
//
//	**bold** __bold__   -> bold          *italic* _italic_ -> italic
//	~~struck~~          -> struck        `code`            -> code
//	```lang ... ```     -> code block    [text](https://…) -> link
//	> quoted lines      -> quote block   - item, * item    -> • item
//	# Heading           -> bold line     | a | b | tables  -> a | b
//	--- (a rule)        -> a line of ─
//
// The same walk without HTML gives the plain text a message falls back to
// when Telegram refuses the formatting (plain).

// format renders Markdown as Telegram HTML.
func format(md string) string { return render(md, true) }

// plain renders Markdown as plain text: the same layout, no markup, links
// as "text (url)".
func plain(md string) string { return render(md, false) }

var (
	headingRe = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*#*\s*$`)
	bulletRe  = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	ruleRe    = regexp.MustCompile(`^\s*([-*_])(\s*[-*_]){2,}\s*$`)
	tableSep  = regexp.MustCompile(`^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$`)
	fenceRe   = regexp.MustCompile("^\\s*(```+|~~~+)\\s*([\\w+#.-]*)")
)

// quoteExpandable is how many lines a quote has before it shows folded.
const quoteExpandable = 8

func render(md string, h bool) string {
	r := renderer{h: h}
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		// A code block: everything up to the closing fence (or the end),
		// verbatim.
		if m := fenceRe.FindStringSubmatch(line); m != nil {
			var code []string
			j := i + 1
			for ; j < len(lines); j++ {
				if strings.HasPrefix(strings.TrimSpace(lines[j]), m[1]) {
					break
				}
				code = append(code, lines[j])
			}
			out = append(out, r.pre(strings.Join(code, "\n"), m[2]))
			i = j
			continue
		}
		// A quote: the run of "> " lines.
		if isQuote(line) {
			var q []string
			for ; i < len(lines) && isQuote(lines[i]); i++ {
				q = append(q, r.line(unquote(lines[i])))
			}
			i--
			out = append(out, r.quote(q))
			continue
		}
		// A table: its rows, without the |---| line.
		if strings.HasPrefix(strings.TrimSpace(line), "|") && i+1 < len(lines) && tableSep.MatchString(lines[i+1]) {
			out = append(out, r.row(line, true))
			for i += 2; i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|"); i++ {
				out = append(out, r.row(lines[i], false))
			}
			i--
			continue
		}
		out = append(out, r.line(line))
	}
	return strings.Join(out, "\n")
}

func isQuote(l string) bool { return strings.HasPrefix(strings.TrimLeft(l, " "), ">") }

func unquote(l string) string {
	l = strings.TrimPrefix(strings.TrimLeft(l, " "), ">")
	return strings.TrimPrefix(l, " ")
}

type renderer struct{ h bool } // h: HTML, else plain text

func (r renderer) esc(s string) string {
	if !r.h {
		return s
	}
	return html.EscapeString(s)
}

func (r renderer) tag(name, inner string) string {
	if !r.h {
		return inner
	}
	return "<" + name + ">" + inner + "</" + name + ">"
}

func (r renderer) pre(code, lang string) string {
	if !r.h {
		return code
	}
	if lang != "" {
		return `<pre><code class="language-` + html.EscapeString(lang) + `">` + html.EscapeString(code) + "</code></pre>"
	}
	return "<pre>" + html.EscapeString(code) + "</pre>"
}

func (r renderer) quote(lines []string) string {
	body := strings.Join(lines, "\n")
	switch {
	case !r.h:
		return "> " + strings.Join(lines, "\n> ")
	case len(lines) > quoteExpandable:
		return "<blockquote expandable>" + body + "</blockquote>"
	}
	return "<blockquote>" + body + "</blockquote>"
}

// row is a table row as cells joined by " | "; the header row bold.
func (r renderer) row(l string, header bool) string {
	l = strings.TrimSpace(l)
	l = strings.TrimSuffix(strings.TrimPrefix(l, "|"), "|")
	var cells []string
	for _, c := range strings.Split(l, "|") {
		c = r.inline(strings.TrimSpace(c))
		if header {
			c = r.tag("b", c)
		}
		cells = append(cells, c)
	}
	return strings.Join(cells, " | ")
}

// line renders one line outside a code block.
func (r renderer) line(l string) string {
	if ruleRe.MatchString(l) {
		return "──────────"
	}
	if m := headingRe.FindStringSubmatch(l); m != nil {
		return r.tag("b", r.inline(m[1]))
	}
	if m := bulletRe.FindStringSubmatch(l); m != nil {
		return m[1] + "• " + r.inline(m[2])
	}
	return r.inline(l)
}

// inline renders the Markdown inside one line.
func (r renderer) inline(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && strings.IndexByte("\\`*_~[]()#>-|!", s[i+1]) >= 0:
			b.WriteString(r.esc(s[i+1 : i+2]))
			i += 2
			continue
		case c == '`':
			n := run(s[i:], '`')
			if end := strings.Index(s[i+n:], s[i:i+n]); end >= 0 {
				code := s[i+n : i+n+end]
				if n > 1 {
					code = strings.TrimSpace(code)
				}
				b.WriteString(r.tag("code", r.esc(code)))
				i += n + end + n
				continue
			}
			b.WriteString(r.esc(s[i : i+n]))
			i += n
			continue
		case c == '[':
			if text, link, n, ok := linkAt(s[i:]); ok {
				if r.h {
					b.WriteString(`<a href="` + html.EscapeString(link) + `">` + r.inline(text) + "</a>")
				} else if text == link {
					b.WriteString(link)
				} else {
					b.WriteString(r.inline(text) + " (" + link + ")")
				}
				i += n
				continue
			}
		case c == 'h' && wordStart(s, i):
			// A bare link is left whole: Telegram links it, and its _ and
			// * are not emphasis.
			if u := bareURL.FindString(s[i:]); u != "" {
				b.WriteString(r.esc(u))
				i += len(u)
				continue
			}
		case c == '*' || c == '_' || c == '~':
			if out, n, ok := r.emphasis(s, i); ok {
				b.WriteString(out)
				i += n
				continue
			}
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(r.esc(s[i : i+size]))
		i += size
	}
	return b.String()
}

var bareURL = regexp.MustCompile(`^https?://[^\s<>]+[^\s<>.,;:!?'")\]]`)

// run is how many c begin s.
func run(s string, c byte) int {
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	return n
}

// emphasis renders the **bold**, *italic*, ~~struck~~ (or _ forms) that
// starts at s[i], and says how many bytes it took.
func (r renderer) emphasis(s string, i int) (string, int, bool) {
	c := s[i]
	n := min(run(s[i:], c), 2)
	tag := map[int]string{1: "i", 2: "b"}[n]
	if c == '~' {
		if n != 2 {
			return "", 0, false
		}
		tag = "s"
	}
	delim := s[i : i+n]
	open := i + n
	// It opens only before a non-space, and _ only at the start of a word
	// (snake_case is not emphasis).
	if open >= len(s) || s[open] == ' ' || s[open] == c {
		return "", 0, false
	}
	if c == '_' && !wordStart(s, i) {
		return "", 0, false
	}
	// The closing delimiter: after a non-space, and for _ at a word's end.
	for j := open + 1; j+n <= len(s); j++ {
		if s[j:j+n] != delim || s[j-1] == ' ' {
			continue
		}
		if j+n < len(s) && s[j+n] == c { // part of a longer run
			continue
		}
		if c == '_' && j+n < len(s) && isWordByte(s, j+n) {
			continue
		}
		return r.tag(tag, r.inline(s[open:j])), j + n - i, true
	}
	return "", 0, false
}

// wordStart: s[i] is not preceded by a letter or digit.
func wordStart(s string, i int) bool {
	if i == 0 {
		return true
	}
	p, _ := utf8.DecodeLastRuneInString(s[:i])
	return !unicode.IsLetter(p) && !unicode.IsDigit(p)
}

func isWordByte(s string, i int) bool {
	p, _ := utf8.DecodeRuneInString(s[i:])
	return unicode.IsLetter(p) || unicode.IsDigit(p)
}

// linkAt reads a [text](url) at the start of s, for a link Telegram opens.
func linkAt(s string) (text, link string, n int, ok bool) {
	depth, close := 0, -1
	for i := 0; i < len(s) && close < 0; i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				close = i
			}
		}
	}
	if close < 0 || close+1 >= len(s) || s[close+1] != '(' {
		return "", "", 0, false
	}
	depth = 0
	for i := close + 1; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				text, link = s[1:close], strings.TrimSpace(s[close+2:i])
				if text == "" || !linkable(link) {
					return "", "", 0, false
				}
				return text, link, i + 1, true
			}
		case ' ':
			// A title ("url "title"") or not a link at all.
			if !strings.HasPrefix(strings.TrimSpace(s[i:]), "\"") {
				return "", "", 0, false
			}
		}
	}
	return "", "", 0, false
}

func linkable(u string) bool {
	if i := strings.Index(u, " \""); i >= 0 { // drop a title
		u = u[:i]
	}
	for _, p := range []string{"https://", "http://", "tg://", "mailto:"} {
		if strings.HasPrefix(u, p) && len(u) > len(p) {
			return !strings.ContainsAny(u, " \n")
		}
	}
	return false
}

// splitMarkdown cuts md into pieces of at most about n bytes (see split),
// closing a code block a cut falls inside and opening it again in the next
// piece, so each piece renders on its own.
func splitMarkdown(md string, n int) []string {
	parts := split(md, n)
	open := "" // the fence line of the block a piece ends inside
	for i, p := range parts {
		if open != "" {
			p = open + "\n" + p
		}
		open = ""
		var fence string
		for _, l := range strings.Split(p, "\n") {
			m := fenceRe.FindStringSubmatch(l)
			switch {
			case m == nil:
			case open == "":
				open, fence = strings.TrimSpace(l), m[1]
			case strings.HasPrefix(strings.TrimSpace(l), fence):
				open = ""
			}
		}
		if open != "" {
			p = strings.TrimRight(p, "\n") + "\n" + fence
		}
		parts[i] = p
	}
	return parts
}
