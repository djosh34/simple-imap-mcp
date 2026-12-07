package mail

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/djosh34/simple-imap-mcp/internal/testmail"
)

func TestParseID(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want ID
	}{
		{"INBOX/17/4821", ID{"INBOX", 17, 4821}},
		{"[Gmail]/Sent Mail/3/9", ID{"[Gmail]/Sent Mail", 3, 9}},
	} {
		got, err := ParseID(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseID(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
		if got.String() != tc.in {
			t.Errorf("String() = %q, want %q", got.String(), tc.in)
		}
	}
	for _, bad := range []string{"", "INBOX", "INBOX/4821", "/1/2", "INBOX/x/2", "INBOX/1/0", "INBOX/1/99999999999"} {
		if _, err := ParseID(bad); err == nil {
			t.Errorf("ParseID(%q): no error", bad)
		}
	}
}

func TestHTMLToText(t *testing.T) {
	for _, tc := range []struct{ name, html, want string }{
		{
			"links keep their full url",
			`<p>See <a href="https://example.com/a/very/long/path?with=query&amp;and=more">the dashboard</a>.</p>`,
			"See [the dashboard](https://example.com/a/very/long/path?with=query&and=more).",
		},
		{
			"hidden parts, styles, scripts and pixels are dropped",
			`<head><title>T</title><style>p{}</style></head><body><div style="display: none">pre</div><script>x()</script>` +
				`<p>Hello</p><img src="t.gif" width="1" height="1"><img alt="Logo" src="l.png"></body>`,
			"Hello\n[image: Logo]",
		},
		{
			"lists and tables",
			`<ul><li>one</li><li>two</li></ul><table><tr><td>Item</td><td>Price</td></tr><tr><td>Tea</td><td>3</td></tr></table>`,
			"- one\n\n- two\n\nItem | Price\nTea | 3",
		},
		{
			"pre keeps its spacing and quotes are marked",
			"<pre>a  b\n\tc</pre><blockquote><p>quoted</p><p>text</p></blockquote>",
			"a  b\n\tc\n\n> quoted\n>\n> text",
		},
	} {
		if got := HTMLToText(tc.html); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

func TestFirstSentences(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"One. Two! Three?", "One. Two!"},
		{"No end mark", "No end mark"},
		{"Version 1.2 is out.\n\nGet it now. Bye.", "Version 1.2 is out. Get it now."},
		{strings.Repeat("é", 500), strings.Repeat("é", 200) + "…"},
		{strings.Repeat("a", 450) + ". no end", strings.Repeat("a", 450) + ". no end"},
		{strings.Repeat("a", 450) + ". " + strings.Repeat("b", 500), strings.Repeat("a", 450) + ". " + strings.Repeat("b", 399) + "…"},
		{"One. Second without end", "One. Second without end"},
		{strings.Repeat("\x80", 500), "…"},
		{strings.Repeat("a", 300) + ". " + strings.Repeat("b", 300) + ". c.", strings.Repeat("a", 300) + ". " + strings.Repeat("b", 300) + "."},
	} {
		if got := firstSentences(tc.in, 2); got != tc.want {
			t.Errorf("firstSentences(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParsePrefersPlainText(t *testing.T) {
	raw := "Subject: x\r\nContent-Type: multipart/alternative; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nplain text\r\n" +
		"--b\r\nContent-Type: text/html\r\n\r\n<p>html text</p>\r\n--b--\r\n"
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if m.Text() != "plain text" || len(m.Attachments) != 0 {
		t.Errorf("text %q, %d attachments", m.Text(), len(m.Attachments))
	}
	m.Plain = " \r\n"
	if m.Text() != "html text" {
		t.Errorf("empty text/plain: text %q, want the HTML as text", m.Text())
	}
}

// When the server takes the mail but never answers, Send must not say
// "not sent": the mail may be out.
func TestSendUnsure(t *testing.T) {
	env := testmail.Start(t, testmail.Options{HangAfterData: true})
	a, err := New(env.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = a.Send(ctx, Outgoing{To: []string{"a@example.com"}, Subject: "x", Body: "x"})
	var unsure *UnsureError
	if !errors.As(err, &unsure) || !strings.HasPrefix(unsure.MessageID, "<") {
		t.Fatalf("err = %v, want an UnsureError with the message id", err)
	}
}

// Any 2xx answer to the mail is a yes, 5xx a clear no.
func TestSendReplyCodes(t *testing.T) {
	for _, tc := range []struct {
		code int
		sent bool
	}{{299, true}, {554, false}} {
		env := testmail.Start(t, testmail.Options{DataReply: tc.code})
		a, err := New(env.Config(t))
		if err != nil {
			t.Fatal(err)
		}
		_, err = a.Send(context.Background(), Outgoing{To: []string{"a@example.com"}, Subject: "x", Body: "x"})
		var unsure *UnsureError
		if (err == nil) != tc.sent || errors.As(err, &unsure) {
			t.Errorf("reply %d: err = %v", tc.code, err)
		}
	}
}

func TestParseUnknownEncodingAndCharset(t *testing.T) {
	for _, enc := range []string{"x-nonsense", "Base64 "} {
		raw := "Subject: x\r\nContent-Type: text/plain; charset=x-nonsense\r\nContent-Transfer-Encoding: " + enc + "\r\n\r\nYWJj\r\n"
		m, err := Parse([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		bad := enc == "x-nonsense"
		if bad && (m.PlainErr == nil || m.Plain != "") || !bad && m.Plain != "abc" {
			t.Errorf("encoding %q: plain %q, err %v", enc, m.Plain, m.PlainErr)
		}
	}
}
