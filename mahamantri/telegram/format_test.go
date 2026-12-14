package telegram

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gopal-lohar/samrajya/mahamantri/bridge"
)

func TestFormatRendersMarkdownAsTelegramHTML(t *testing.T) {
	for _, c := range []struct{ md, want string }{
		// Text is escaped, whatever it holds.
		{"a < b && c > d", "a &lt; b &amp;&amp; c &gt; d"},
		{"<b>not bold</b>", "&lt;b&gt;not bold&lt;/b&gt;"},
		{"**Gift letter** fixed", "<b>Gift letter</b> fixed"},
		{"__bold__ and *it* and _it_ and ~~gone~~", "<b>bold</b> and <i>it</i> and <i>it</i> and <s>gone</s>"},
		{"**bold with *italic* inside**", "<b>bold with <i>italic</i> inside</b>"},
		// Not emphasis: snake_case, spaced stars, an unclosed delimiter.
		{"run samrajya_reply_now", "run samrajya_reply_now"},
		{"2 * 3 * 4", "2 * 3 * 4"},
		{"**half open", "**half open"},
		// Code keeps its characters, escaped, and no Markdown inside.
		{"run `a<b && **c**`", "run <code>a&lt;b &amp;&amp; **c**</code>"},
		{"``x ` y``", "<code>x ` y</code>"},
		{"```go\nif a < b {\n\t**x**\n}\n```", "<pre><code class=\"language-go\">if a &lt; b {\n\t**x**\n}</code></pre>"},
		{"```\nopen < block", "<pre>open &lt; block</pre>"},
		// Links: http(s) only, the URL attribute-escaped.
		{"[PR 31](https://example.com/pull/31?a=1&b=\"2\")", `<a href="https://example.com/pull/31?a=1&amp;b=&#34;2&#34;">PR 31</a>`},
		{"[**bold** link](https://example.com/x_(y))", `<a href="https://example.com/x_(y)"><b>bold</b> link</a>`},
		{"[run](javascript:alert(1))", "[run](javascript:alert(1))"},
		{"see https://example.com/a_b_c_ and _this_", "see https://example.com/a_b_c_ and <i>this</i>"},
		// Lines: bullets, headings, quotes, rules, tables.
		{"- one\n* two\n  - nested", "• one\n• two\n  • nested"},
		{"## Shipped", "<b>Shipped</b>"},
		{"> quoted <x>\n> **two**\nafter", "<blockquote>quoted &lt;x&gt;\n<b>two</b></blockquote>\nafter"},
		{"> " + strings.Repeat("l\n> ", 9) + "l", "<blockquote expandable>" + strings.Repeat("l\n", 9) + "l</blockquote>"},
		{"above\n---\nbelow", "above\n──────────\nbelow"},
		{"| Field | State |\n|---|:--:|\n| name | `ok` |", "<b>Field</b> | <b>State</b>\nname | <code>ok</code>"},
		{`not \*italic\*`, "not *italic*"},
	} {
		if got := format(c.md); got != c.want {
			t.Errorf("format(%q)\n got %q\nwant %q", c.md, got, c.want)
		}
	}
}

func TestPlainKeepsTheLayoutWithoutMarkup(t *testing.T) {
	md := "## Shipped\n- **Gift letter** `a<b`\n- [PR 31](https://example.com/pull/31)\n> said"
	want := "Shipped\n• Gift letter a<b\n• PR 31 (https://example.com/pull/31)\n> said"
	if got := plain(md); got != want {
		t.Errorf("plain\n got %q\nwant %q", got, want)
	}
}

func TestSplitClosesAndReopensACodeBlock(t *testing.T) {
	md := "intro\n```sh\n" + strings.Repeat("echo hello world\n", 400) + "```\nafter"
	parts := splitMarkdown(md, maxText)
	if len(parts) < 2 {
		t.Fatalf("%d parts", len(parts))
	}
	for i, p := range parts {
		if strings.Count(p, "```")%2 != 0 {
			t.Errorf("part %d leaves a code block open", i)
		}
		if out := format(p); strings.Count(out, "<pre>")+strings.Count(out, "<pre><code") == 0 {
			t.Errorf("part %d has no code block: %.80q", i, out)
		}
	}
	if !strings.HasPrefix(parts[1], "```sh\n") || !strings.HasSuffix(parts[len(parts)-1], "after") {
		t.Errorf("parts %.40q ... %.40q", parts[1], parts[len(parts)-1])
	}
}

func TestSendsAreHTMLAndFallBackToPlainText(t *testing.T) {
	api, bot, _ := setup(t)
	ctx := context.Background()
	if _, err := bot.Deliver(ctx, "telegram:7", "11", "**Done** a<b"); err != nil {
		t.Fatal(err)
	}
	s := api.called("sendMessage")
	if len(s) != 1 || !strings.Contains(s[0], `"parse_mode":"HTML"`) || !strings.Contains(s[0], textField("<b>Done</b> a&lt;b")) {
		t.Errorf("sent %q", s)
	}
	// Refused: sent again as plain text, and nothing is lost.
	api.refuseHTML = true
	p, err := bot.Deliver(ctx, "telegram:7", "11", "**Done** a<b")
	if err != nil || p.ID == "" {
		t.Fatalf("posted %+v %v", p, err)
	}
	s = api.called("sendMessage")[1:]
	if len(s) != 2 || !strings.Contains(s[1], textField("Done a<b")) || strings.Contains(s[1], "parse_mode") {
		t.Errorf("fallback %q", s)
	}
	if err := bot.Edit(ctx, "telegram:7", "501", "- **x**", nil); err != nil {
		t.Fatal(err)
	}
	e := api.called("editMessageText")
	if len(e) != 2 || !strings.Contains(e[0], "parse_mode") || !strings.Contains(e[1], textField("• x")) || strings.Contains(e[1], "parse_mode") {
		t.Errorf("edits %q", e)
	}
}

func TestACaptionFallsBackToPlainText(t *testing.T) {
	api := &uploadAPI{refuseHTML: true}
	ts := httptest.NewServer(api)
	defer ts.Close()
	bot := &Bot{Token: "T", URL: ts.URL, Logger: log.New(io.Discard, "", 0)}
	shot := filepath.Join(t.TempDir(), "shot.png")
	os.WriteFile(shot, []byte("png"), 0o600)
	p, err := bot.DeliverFiles(context.Background(), "telegram:7", "11", "**Before** <after>", []bridge.File{{Path: shot, Name: "shot.png", Size: 3}}, nil)
	if err != nil || p.ID == "" {
		t.Fatalf("posted %+v %v", p, err)
	}
	if len(api.sends) != 2 || api.sends[0] != "refused sendPhoto" || !strings.Contains(api.sends[1], "caption=Before <after> ") {
		t.Errorf("sends %q", api.sends)
	}
}

// textField is "text":s as encoding/json writes it in a call's body.
func textField(s string) string {
	b, _ := json.Marshal(s)
	return `"text":` + string(b)
}
