// Prototype for issue #35. Throwaway.
// Question: is "use the text/plain part when it is non-empty, else convert the
// HTML with a small walker over golang.org/x/net/html" readable on real mail?
//
// Run: go run . <eml-folder> <out-folder>
// Writes per .eml: <name>.clean.txt, <name>.html (if any), <name>.walker.txt (if any).
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
	"golang.org/x/text/encoding/charmap"
)

func main() {
	// like browsers (WHATWG): ISO-8859-1 labels are read as windows-1252, so a stray 0x80 is €
	charset.RegisterEncoding("iso-8859-1", charmap.Windows1252)
	in, out := os.Args[1], os.Args[2]
	os.MkdirAll(out, 0o755)
	files, _ := filepath.Glob(filepath.Join(in, "*.eml"))
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".eml")
		if err := one(f, filepath.Join(out, name)); err != nil {
			fmt.Println(name, "ERROR", err)
			continue
		}
		fmt.Println(name, "ok")
	}
}

func one(path, base string) error {
	fh, err := os.Open(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	mr, err := mail.CreateReader(fh)
	if err != nil && mr == nil {
		return err
	}
	h := mr.Header
	var plain, htm string
	var atts []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		b, _ := io.ReadAll(p.Body)
		switch ph := p.Header.(type) {
		case *mail.InlineHeader:
			ct, _, _ := ph.ContentType()
			switch {
			case ct == "text/plain" && plain == "":
				plain = string(b)
			case ct == "text/html" && htm == "":
				htm = string(b)
			default:
				_, cd, _ := ph.ContentDisposition()
				fn := cd["filename"]
				atts = append(atts, fmt.Sprintf("%d. %s  %s  %d B (inline)", len(atts)+1, fn, ct, len(b)))
			}
		case *mail.AttachmentHeader:
			fn, _ := ph.Filename()
			ct, _, _ := ph.ContentType()
			atts = append(atts, fmt.Sprintf("%d. %s  %s  %d B", len(atts)+1, fn, ct, len(b)))
		}
	}
	addr := func(k string) string {
		l, err := h.AddressList(k)
		if err != nil {
			return h.Get(k)
		}
		var s []string
		for _, a := range l {
			if a.Name == "" {
				s = append(s, "<"+a.Address+">")
			} else {
				s = append(s, fmt.Sprintf("%q <%s>", a.Name, a.Address))
			}
		}
		return strings.Join(s, ", ")
	}
	subj, _ := h.Subject()
	date, _ := h.Date()
	mid, _ := h.MessageID()
	var sb strings.Builder
	fmt.Fprintf(&sb, "id: INBOX/<uid>\nfrom: %s\nreply_to: %s\nto: %s\ncc: %s\ndate: %s\nsubject: %s\nmessage_id: <%s>\nin_reply_to: %s\nattachments:\n",
		addr("From"), addr("Reply-To"), addr("To"), addr("Cc"), date.Format("2006-01-02T15:04:05-07:00"), subj, mid, h.Get("In-Reply-To"))
	for _, a := range atts {
		sb.WriteString("  " + a + "\n")
	}
	sb.WriteString("\n")
	var walked string
	if htm != "" {
		walked = htmlToText(htm)
		os.WriteFile(base+".html", []byte(htm), 0o644)
		os.WriteFile(base+".walker.txt", []byte(walked+"\n"), 0o644)
	}
	if strings.TrimSpace(plain) != "" {
		sb.WriteString(strings.TrimSpace(plain))
	} else {
		sb.WriteString(walked)
	}
	return os.WriteFile(base+".clean.txt", []byte(sb.String()+"\n"), 0o644)
}

// ---- the walker ----

var blocks = map[string]bool{"p": true, "div": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "li": true, "table": true, "hr": true,
	"section": true, "article": true, "header": true, "footer": true, "center": true, "address": true, "dl": true, "dt": true, "dd": true}

var ws = regexp.MustCompile(`[ \t\r\n\f\v\x{00a0}]+`)

func attr(n *html.Node, k string) string {
	for _, a := range n.Attr {
		if a.Key == k {
			return a.Val
		}
	}
	return ""
}

func hidden(n *html.Node) bool {
	st := strings.ReplaceAll(strings.ToLower(attr(n, "style")), " ", "")
	if strings.Contains(st, "display:none") || attr(n, "hidden") != "" {
		return true
	}
	if n.Data == "img" {
		w, h := attr(n, "width"), attr(n, "height")
		if (w == "1" || w == "0") && (h == "1" || h == "0") || strings.Contains(st, "width:1px") {
			return true
		}
	}
	return false
}

func walk(n *html.Node, b *strings.Builder) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(ws.ReplaceAllString(n.Data, " "))
		return
	case html.CommentNode:
		return
	case html.ElementNode:
		switch n.Data {
		case "head", "script", "style", "title", "noscript":
			return
		}
		if hidden(n) {
			return
		}
		switch n.Data {
		case "br":
			b.WriteString("\n")
			return
		case "img":
			if alt := strings.TrimSpace(attr(n, "alt")); alt != "" {
				b.WriteString("[image: " + alt + "]")
			}
			return
		case "a":
			var in strings.Builder
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, &in)
			}
			txt := strings.TrimSpace(ws.ReplaceAllString(in.String(), " "))
			u := attr(n, "href")
			switch {
			case u == "" || strings.HasPrefix(u, "#") || txt == u || "mailto:"+txt == u:
				b.WriteString(txt)
			case txt == "":
			default:
				b.WriteString("[" + txt + "](" + u + ")")
			}
			return
		case "pre":
			b.WriteString("\n\u00a0" + strings.ReplaceAll(text(n), "\n", "\n\u00a0") + "\n")
			return
		case "blockquote":
			var in strings.Builder
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, &in)
			}
			b.WriteString("\n")
			for _, l := range strings.Split(tidy(in.String()), "\n") {
				b.WriteString("\u00a0> " + l + "\n")
			}
			return
		case "tr":
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, b)
			}
			b.WriteString("\n")
			return
		case "td", "th":
			if n.PrevSibling != nil && prevCell(n) {
				b.WriteString(" | ")
			}
		}
		if blocks[n.Data] {
			b.WriteString("\n")
		}
		if n.Data == "li" {
			b.WriteString("- ")
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, b)
	}
	if n.Type == html.ElementNode && blocks[n.Data] {
		b.WriteString("\n")
	}
}

// a | only goes between cells when an earlier sibling cell exists
func prevCell(n *html.Node) bool {
	for p := n.PrevSibling; p != nil; p = p.PrevSibling {
		if p.Type == html.ElementNode && (p.Data == "td" || p.Data == "th") {
			return true
		}
	}
	return false
}

func text(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var s string
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		s += text(c)
	}
	return strings.Trim(s, "\n")
}

func htmlToText(s string) string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return s
	}
	var b strings.Builder
	walk(doc, &b)
	return tidy(b.String())
}

// lines starting with U+00A0 are preformatted: keep their inner spacing.
func tidy(s string) string {
	var out []string
	blank := true
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "\u00a0") {
			out = append(out, strings.TrimRight(strings.TrimPrefix(l, "\u00a0"), " "))
			blank = false
			continue
		}
		l = strings.TrimSpace(ws.ReplaceAllString(l, " "))
		l = strings.TrimSpace(strings.Trim(l, "|"))
		if l == "" {
			if !blank {
				out = append(out, "")
			}
			blank = true
			continue
		}
		blank = false
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
