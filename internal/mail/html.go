package mail

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

// HTMLToText turns a mail's HTML into readable plain text. It is the last
// resort when a mail has no text/plain part. Links become [text](url) at full
// length; hidden elements, tracking pixels, styles and scripts are dropped.
func HTMLToText(s string) string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		// html.Parse only fails when reading fails, which a string reader never does.
		return s
	}
	var b strings.Builder
	walk(doc, &b)
	return tidy(b.String())
}

var blockTags = map[string]bool{
	"p": true, "div": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "li": true, "table": true, "hr": true,
	"section": true, "article": true, "header": true, "footer": true, "center": true,
	"address": true, "dl": true, "dt": true, "dd": true,
}

var spaces = regexp.MustCompile(`[ \t\r\n\f\v\x{00a0}]+`)

// pre marks a line whose inner spacing tidy must keep (from <pre> and quotes).
const pre = " "

func walk(n *html.Node, b *strings.Builder) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(spaces.ReplaceAllString(n.Data, " "))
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
			writeLink(n, b)
			return
		case "pre":
			b.WriteString("\n" + pre + strings.ReplaceAll(innerText(n), "\n", "\n"+pre) + "\n")
			return
		case "blockquote":
			var in strings.Builder
			walkChildren(n, &in)
			b.WriteString("\n")
			for _, l := range strings.Split(tidy(in.String()), "\n") {
				b.WriteString(pre + "> " + l + "\n")
			}
			return
		case "tr":
			walkChildren(n, b)
			b.WriteString("\n")
			return
		case "td", "th":
			if hasCellBefore(n) {
				b.WriteString(" | ")
			}
		}
		if blockTags[n.Data] {
			b.WriteString("\n")
		}
		if n.Data == "li" {
			b.WriteString("- ")
		}
	}
	walkChildren(n, b)
	if n.Type == html.ElementNode && blockTags[n.Data] {
		b.WriteString("\n")
	}
}

func walkChildren(n *html.Node, b *strings.Builder) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, b)
	}
}

func writeLink(n *html.Node, b *strings.Builder) {
	var in strings.Builder
	walkChildren(n, &in)
	text := strings.TrimSpace(spaces.ReplaceAllString(in.String(), " "))
	href := attr(n, "href")
	switch {
	case href == "" || strings.HasPrefix(href, "#") || text == href || "mailto:"+text == href:
		b.WriteString(text)
	case text == "":
	default:
		b.WriteString("[" + text + "](" + href + ")")
	}
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hidden(n *html.Node) bool {
	style := strings.ReplaceAll(strings.ToLower(attr(n, "style")), " ", "")
	if strings.Contains(style, "display:none") {
		return true
	}
	for _, a := range n.Attr {
		if a.Key == "hidden" {
			return true
		}
	}
	if n.Data == "img" {
		w, h := attr(n, "width"), attr(n, "height")
		tiny := func(s string) bool { return s == "0" || s == "1" }
		if tiny(w) && tiny(h) || strings.Contains(style, "width:1px") {
			return true
		}
	}
	return false
}

// hasCellBefore reports whether a table cell has an earlier sibling cell, so
// a " | " goes only between cells.
func hasCellBefore(n *html.Node) bool {
	for p := n.PrevSibling; p != nil; p = p.PrevSibling {
		if p.Type == html.ElementNode && (p.Data == "td" || p.Data == "th") {
			return true
		}
	}
	return false
}

func innerText(n *html.Node) string {
	var b strings.Builder
	var collect func(*html.Node)
	collect = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collect(c)
		}
	}
	collect(n)
	return strings.Trim(b.String(), "\n")
}

// tidy collapses spaces and runs of blank lines. Lines that start with pre
// keep their inner spacing.
func tidy(s string) string {
	var out []string
	blank := true
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, pre) {
			out = append(out, strings.TrimRight(strings.TrimPrefix(l, pre), " "))
			blank = false
			continue
		}
		l = strings.TrimSpace(spaces.ReplaceAllString(l, " "))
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
