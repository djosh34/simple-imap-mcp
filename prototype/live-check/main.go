// THROWAWAY PROTOTYPE for issue #33.
//
// Question: what do ChatGPT and dots actually do with our tools?
//   - Does the model see an image result? A PDF blob? (fake mail m3 has a PNG
//     with the word PELICAN and a PDF with the word MARMALADE; neither word is
//     anywhere else, so if the model says it, it saw the file.)
//   - Do send/update (no readOnlyHint) show up, and do they ask for approval?
//   - Does openai/fileParams hand send a working download_url?
//   - Does a mail.received webhook (MCP Events) wake a Work chat or a dot?
//
// Everything is fake and hardcoded. Every MCP message, tool call and webhook
// attempt is logged to stdout.
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	tunnelclient "github.com/openai/tunnel-client"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

var (
	flagAddr       = flag.String("addr", "127.0.0.1:8765", "loopback HTTP address (serves /mcp and /trigger)")
	flagTunnelID   = flag.String("tunnel-id", "", "OpenAI Secure MCP Tunnel id; empty = no tunnel")
	flagKeyFile    = flag.String("key-file", "", "file holding the restricted Platform key (Tunnels Read + Use)")
	flagSubs       = flag.String("subs", "subscriptions.json", "where event subscriptions are stored")
	flagLocalHooks = flag.Bool("allow-local-callbacks", false, "TEST ONLY: allow http:// and loopback webhook URLs")
)

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	log.SetOutput(os.Stdout)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	loadSubs()

	// HTTP on loopback, for local tests.
	mux := http.NewServeMux()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newServer() }, &mcp.StreamableHTTPOptions{JSONResponse: true})
	mux.Handle("/mcp", logHTTP(injectEventsCapHTTP(h)))
	mux.HandleFunc("/trigger", handleTrigger)
	go func() {
		log.Printf("HTTP: listening on http://%s/mcp  (fire an event: curl -X POST http://%s/trigger)", *flagAddr, *flagAddr)
		log.Fatal(http.ListenAndServe(*flagAddr, mux))
	}()

	if *flagTunnelID == "" && *flagKeyFile == "" {
		log.Printf("TUNNEL: no -tunnel-id/-key-file, running loopback only")
		<-ctx.Done()
		return
	}
	if *flagTunnelID == "" || *flagKeyFile == "" {
		log.Fatal("TUNNEL: need both -tunnel-id and -key-file")
	}
	keyBytes, err := os.ReadFile(*flagKeyFile)
	if err != nil {
		log.Fatalf("TUNNEL: read key file: %v", err)
	}
	key := strings.TrimSpace(string(keyBytes))

	serverT, tunnelT := mcp.NewInMemoryTransports()
	go func() {
		err := newServer().Run(ctx, &capTransport{serverT})
		log.Printf("TUNNEL: in-memory MCP server stopped: %v", err)
	}()
	client, err := tunnelclient.New(tunnelclient.Config{TunnelID: *flagTunnelID, APIKey: key}, tunnelT)
	if err != nil {
		log.Fatalf("TUNNEL: new: %v", err)
	}
	if err := client.Start(ctx); err != nil {
		log.Fatalf("TUNNEL: start: %v", err)
	}
	if err := client.WaitUntilReady(ctx); err != nil {
		log.Fatalf("TUNNEL: wait ready: %v", err)
	}
	log.Printf("TUNNEL: connected, tunnel %s", *flagTunnelID)
	select {
	case <-ctx.Done():
	case <-client.Done():
		log.Printf("TUNNEL: runtime stopped")
	}
	stopCtx, c2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer c2()
	_ = client.Stop(stopCtx)
}

// ---------------------------------------------------------------- logging

var (
	reSecret = regexp.MustCompile(`whsec_[A-Za-z0-9+/=]+`)
	reQuery  = regexp.MustCompile(`("download_url":"[^"?]*)\?[^"]*`)
)

func short(b []byte) string {
	s := string(b)
	// Never log signing secrets or download URL tokens.
	s = reSecret.ReplaceAllString(s, "whsec_[redacted]")
	s = reQuery.ReplaceAllString(s, "$1?[redacted]")
	// Shorten long base64 so logs stay readable.
	for _, k := range []string{`"data":"`, `"blob":"`} {
		for i := 0; ; {
			j := strings.Index(s[i:], k)
			if j < 0 {
				break
			}
			start := i + j + len(k)
			end := strings.Index(s[start:], `"`)
			if end > 80 {
				s = s[:start] + s[start:start+40] + fmt.Sprintf("...(%d chars)", end) + s[start+end:]
			}
			i = start
		}
	}
	if len(s) > 4000 {
		s = s[:4000] + fmt.Sprintf("...(%d bytes)", len(s))
	}
	return s
}

func logHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		log.Printf("HTTP %s %s proto=%q session=%q body=%s", r.Method, r.URL.Path, r.Header.Get("Mcp-Protocol-Version"), r.Header.Get("Mcp-Session-Id"), short(body))
		next.ServeHTTP(w, r)
	})
}

func logMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		p, _ := json.Marshal(req.GetParams())
		log.Printf("MCP <- %s %s", method, short(p))
		t := time.Now()
		res, err := next(ctx, method, req)
		r, _ := json.Marshal(res)
		log.Printf("MCP -> %s (%s) err=%v result=%s", method, time.Since(t).Round(time.Millisecond), err, short(r))
		return res, err
	}
}

// ---------------------------------------------- "events" capability inject
//
// OpenAI wants a top-level capabilities.events = {} in initialize (and in
// server/discover). go-sdk's ServerCapabilities has no such field, so we patch
// the JSON on the way out.

var capNeedle = []byte(`"capabilities":{`)

func patchCaps(b []byte) []byte {
	if !bytes.Contains(b, capNeedle) || bytes.Contains(b, []byte(`"events":{}`)) {
		return b
	}
	return bytes.Replace(b, capNeedle, []byte(`"capabilities":{"events":{},`), 1)
}

type capWriter struct{ http.ResponseWriter }

func (w capWriter) Write(b []byte) (int, error) {
	nb := patchCaps(b)
	if _, err := w.ResponseWriter.Write(nb); err != nil {
		return 0, err
	}
	return len(b), nil
}
func (w capWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func injectEventsCapHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Del("Content-Length")
		next.ServeHTTP(capWriter{w}, r)
	})
}

type capTransport struct{ mcp.Transport }

func (t *capTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &capConn{c}, nil
}

type capConn struct{ mcp.Connection }

func (c *capConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	m, err := c.Connection.Read(ctx)
	if err == nil {
		b, _ := jsonrpc.EncodeMessage(m)
		log.Printf("TUNNEL <- %s", short(b))
	}
	return m, err
}

func (c *capConn) Write(ctx context.Context, m jsonrpc.Message) error {
	if r, ok := m.(*jsonrpc.Response); ok && r.Result != nil {
		r.Result = patchCaps(r.Result)
	}
	b, _ := jsonrpc.EncodeMessage(m)
	log.Printf("TUNNEL -> %s", short(b))
	return c.Connection.Write(ctx, m)
}

// ---------------------------------------------------------------- fake mail

type attachment struct {
	Name, Type string
	Data       []byte
}

type mail struct {
	ID, Mailbox, From, To, Subject, Body string
	Date                                 time.Time
	Unread, Flagged                      bool
	Attachments                          []attachment
}

var (
	mailMu sync.Mutex
	mails  = []*mail{
		{ID: "m1", Mailbox: "INBOX", From: "alice@example.com", To: "me@example.com", Subject: "Lunch on Friday?",
			Body: "Hi! Are you free for lunch on Friday? I was thinking of the new noodle place. Let me know by Thursday.",
			Date: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC), Unread: true},
		{ID: "m2", Mailbox: "INBOX", From: "billing@example.net", To: "me@example.com", Subject: "Your invoice for November",
			Body: "Your invoice for November is ready. The amount due is 42.00 EUR. Payment is due on 15 December.",
			Date: time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)},
		{ID: "m3", Mailbox: "INBOX", From: "bob@example.org", To: "me@example.com", Subject: "Two files for you",
			Body: "Hello. I attached a picture and a PDF. Each one contains a single word. Can you tell me both words?",
			Date: time.Date(2026, 12, 5, 11, 15, 0, 0, time.UTC), Unread: true,
			Attachments: []attachment{
				{Name: "picture.png", Type: "image/png", Data: makePNG("PELICAN")},
				{Name: "document.pdf", Type: "application/pdf", Data: makePDF("MARMALADE")},
			}},
		{ID: "m4", Mailbox: "Archive", From: "carol@example.com", To: "me@example.com", Subject: "Old project notes",
			Body: "These are the notes from the old project. Nothing urgent. Keep them for reference.",
			Date: time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)},
	}
)

func findMail(id string) *mail {
	for _, m := range mails {
		if m.ID == id {
			return m
		}
	}
	return nil
}

func snippet(s string) string {
	n := 0
	for i, r := range s {
		if (r == '.' || r == '!' || r == '?') && (i+1 == len(s) || s[i+1] == ' ') {
			if n++; n == 2 {
				return s[:i+1]
			}
		}
	}
	return s
}

func makePNG(word string) []byte {
	small := image.NewRGBA(image.Rect(0, 0, 7*len(word)+8, 20))
	draw.Draw(small, small.Bounds(), image.White, image.Point{}, draw.Src)
	d := &font.Drawer{Dst: small, Src: image.NewUniform(color.RGBA{0, 0, 160, 255}), Face: basicfont.Face7x13, Dot: fixed.P(4, 15)}
	d.DrawString(word)
	const k = 8
	big := image.NewRGBA(image.Rect(0, 0, small.Bounds().Dx()*k, small.Bounds().Dy()*k))
	for y := 0; y < big.Bounds().Dy(); y++ {
		for x := 0; x < big.Bounds().Dx(); x++ {
			big.Set(x, y, small.At(x/k, y/k))
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, big)
	return buf.Bytes()
}

func makePDF(word string) []byte {
	content := fmt.Sprintf("BT /F1 48 Tf 72 700 Td (%s) Tj ET", word)
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offs := []int{}
	for i, o := range objs {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, x)
	return b.Bytes()
}

// ---------------------------------------------------------------- tools

func ptr[T any](v T) *T { return &v }

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func errResult(s string) *mcp.CallToolResult {
	r := textResult(s)
	r.IsError = true
	return r
}

var fileObject = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"download_url": map[string]any{"type": "string"},
		"file_id":      map[string]any{"type": "string"},
		"mime_type":    map[string]any{"type": "string"},
		"file_name":    map[string]any{"type": "string"},
	},
	"required":             []string{"download_url", "file_id"},
	"additionalProperties": false,
}

func newServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "simple-imap-mcp-live-check", Version: "0.0.1"}, nil)
	s.AddReceivingMiddleware(logMiddleware)

	s.AddTool(&mcp.Tool{
		Name:        "search",
		Description: "Search mail. All filters are optional. Returns newest first: id, date, from, subject, unread, attachment count and the first two sentences.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"mailbox": map[string]any{"type": "string", "description": "Mailbox name, default INBOX. Known: INBOX, Archive, Sent."},
				"from":    map[string]any{"type": "string"},
				"to":      map[string]any{"type": "string"},
				"subject": map[string]any{"type": "string"},
				"text":    map[string]any{"type": "string", "description": "Text anywhere in the mail."},
				"since":   map[string]any{"type": "string", "description": "Date, YYYY-MM-DD, inclusive."},
				"before":  map[string]any{"type": "string", "description": "Date, YYYY-MM-DD, exclusive."},
				"unread":  map[string]any{"type": "boolean", "description": "true = only unread, false = only read, omit = both."},
				"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			},
			"additionalProperties": false,
		},
	}, toolSearch)

	s.AddTool(&mcp.Tool{
		Name:        "read",
		Description: "Read one mail by id. format=clean (default) gives headers and text; raw gives the RFC 822 source. attachment=N (1-based) returns that attachment instead: images as an image, PDFs as an embedded file.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":         map[string]any{"type": "string"},
				"format":     map[string]any{"type": "string", "enum": []string{"clean", "raw"}},
				"attachment": map[string]any{"type": "integer", "minimum": 1},
			},
			"required":             []string{"id"},
			"additionalProperties": false,
		},
	}, toolRead)

	s.AddTool(&mcp.Tool{
		Name:        "send",
		Description: "Send a plain-text mail. reply_to_id makes it a reply. Files the user gives can be attached.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
		Meta:        mcp.Meta{"openai/fileParams": []string{"attachments"}},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"cc":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"bcc":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"subject":     map[string]any{"type": "string"},
				"body":        map[string]any{"type": "string", "description": "Plain text only."},
				"reply_to_id": map[string]any{"type": "string"},
				"attachments": map[string]any{"type": "array", "items": fileObject},
			},
			"required":             []string{"to", "subject", "body"},
			"additionalProperties": false,
		},
	}, toolSend)

	s.AddTool(&mcp.Tool{
		Name:        "update",
		Description: "Change mails: mark read/unread, flag/unflag, move to a mailbox, or delete.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: ptr(true), OpenWorldHint: ptr(false)},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ids":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1},
				"read":    map[string]any{"type": "boolean"},
				"flagged": map[string]any{"type": "boolean"},
				"move_to": map[string]any{"type": "string"},
				"delete":  map[string]any{"type": "boolean"},
			},
			"required":             []string{"ids"},
			"additionalProperties": false,
		},
	}, toolUpdate)

	mustAdd(mcp.AddReceivingCustomMethod(s, "events/list", eventsList))
	mustAdd(mcp.AddReceivingCustomMethod(s, "events/subscribe", eventsSubscribe))
	mustAdd(mcp.AddReceivingCustomMethod(s, "events/unsubscribe", eventsUnsubscribe))
	return s
}

func mustAdd(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func args[T any](req *mcp.CallToolRequest) (T, error) {
	var v T
	err := json.Unmarshal(req.Params.Arguments, &v)
	log.Printf("TOOL %s args=%s", req.Params.Name, short(req.Params.Arguments))
	return v, err
}

func toolSearch(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, err := args[struct {
		Mailbox, From, To, Subject, Text, Since, Before string
		Unread                                          *bool
		Limit                                           int
	}](req)
	if err != nil {
		return errResult(err.Error()), nil
	}
	if a.Mailbox == "" {
		a.Mailbox = "INBOX"
	}
	if a.Limit == 0 {
		a.Limit = 20
	}
	has := func(hay, needle string) bool { return strings.Contains(strings.ToLower(hay), strings.ToLower(needle)) }
	type row struct {
		ID          string `json:"id"`
		Date        string `json:"date"`
		From        string `json:"from"`
		Subject     string `json:"subject"`
		Unread      bool   `json:"unread"`
		Attachments int    `json:"attachments"`
		Snippet     string `json:"snippet"`
	}
	mailMu.Lock()
	var rows []row
	for _, m := range mails {
		day := m.Date.Format("2006-01-02")
		if !strings.EqualFold(m.Mailbox, a.Mailbox) || !has(m.From, a.From) || !has(m.To, a.To) || !has(m.Subject, a.Subject) ||
			!(has(m.Body, a.Text) || has(m.Subject, a.Text)) || (a.Since != "" && day < a.Since) || (a.Before != "" && day >= a.Before) ||
			(a.Unread != nil && *a.Unread != m.Unread) {
			continue
		}
		rows = append(rows, row{m.ID, m.Date.Format(time.RFC3339), m.From, m.Subject, m.Unread, len(m.Attachments), snippet(m.Body)})
	}
	mailMu.Unlock()
	sort.Slice(rows, func(i, j int) bool { return rows[i].Date > rows[j].Date })
	if len(rows) > a.Limit {
		rows = rows[:a.Limit]
	}
	b, _ := json.MarshalIndent(map[string]any{"mailbox": a.Mailbox, "count": len(rows), "mails": rows}, "", "  ")
	r := textResult(string(b))
	r.StructuredContent = map[string]any{"mailbox": a.Mailbox, "count": len(rows), "mails": rows}
	return r, nil
}

func toolRead(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, err := args[struct {
		ID, Format string
		Attachment int
	}](req)
	if err != nil {
		return errResult(err.Error()), nil
	}
	mailMu.Lock()
	defer mailMu.Unlock()
	m := findMail(a.ID)
	if m == nil {
		return errResult("no mail with id " + a.ID), nil
	}
	if a.Attachment > 0 {
		if a.Attachment > len(m.Attachments) {
			return errResult(fmt.Sprintf("mail %s has %d attachments", m.ID, len(m.Attachments))), nil
		}
		at := m.Attachments[a.Attachment-1]
		label := &mcp.TextContent{Text: fmt.Sprintf("Attachment %d of mail %s: %s (%s, %d bytes)", a.Attachment, m.ID, at.Name, at.Type, len(at.Data))}
		switch {
		case strings.HasPrefix(at.Type, "image/"):
			return &mcp.CallToolResult{Content: []mcp.Content{label, &mcp.ImageContent{Data: at.Data, MIMEType: at.Type}}}, nil
		default:
			return &mcp.CallToolResult{Content: []mcp.Content{label, &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
				URI: fmt.Sprintf("mail://%s/attachments/%d/%s", m.ID, a.Attachment, at.Name), MIMEType: at.Type, Blob: at.Data}}}}, nil
		}
	}
	m.Unread = false // reading marks it read (owner decision in #16)
	if a.Format == "raw" {
		return textResult(fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@example.invalid>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
			m.From, m.To, m.Subject, m.Date.Format(time.RFC1123Z), m.ID, m.Body)), nil
	}
	var atts []string
	for i, at := range m.Attachments {
		atts = append(atts, fmt.Sprintf("  %d. %s (%s, %d bytes)", i+1, at.Name, at.Type, len(at.Data)))
	}
	s := fmt.Sprintf("id: %s\nmailbox: %s\nfrom: %s\nto: %s\ndate: %s\nsubject: %s\nflagged: %v\n\n%s\n", m.ID, m.Mailbox, m.From, m.To, m.Date.Format(time.RFC3339), m.Subject, m.Flagged, m.Body)
	if len(atts) > 0 {
		s += "\nattachments (use read with attachment=N):\n" + strings.Join(atts, "\n") + "\n"
	}
	return textResult(s), nil
}

const maxDownload = 25 << 20

func toolSend(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, err := args[struct {
		To, Cc, Bcc   []string
		Subject, Body string
		ReplyToID     string `json:"reply_to_id"`
		Attachments   []struct {
			DownloadURL string `json:"download_url"`
			FileID      string `json:"file_id"`
			MimeType    string `json:"mime_type"`
			FileName    string `json:"file_name"`
		}
	}](req)
	if err != nil {
		return errResult(err.Error()), nil
	}
	var lines []string
	for i, at := range a.Attachments {
		u, _ := url.Parse(at.DownloadURL)
		host := ""
		if u != nil {
			host = u.Scheme + "://" + u.Host + u.Path
		}
		log.Printf("SEND attachment %d: file_id=%q file_name=%q mime_type=%q url=%s (query hidden)", i+1, at.FileID, at.FileName, at.MimeType, host)
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, at.DownloadURL, nil)
		if err != nil {
			lines = append(lines, fmt.Sprintf("attachment %d: bad url: %v", i+1, err))
			continue
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			log.Printf("SEND attachment %d: download error: %v", i+1, err)
			lines = append(lines, fmt.Sprintf("attachment %d: download failed: %v", i+1, err))
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
		resp.Body.Close()
		if len(data) > maxDownload {
			log.Printf("SEND attachment %d: over 25 MB, refused", i+1)
			lines = append(lines, fmt.Sprintf("attachment %d: over 25 MB, refused", i+1))
			continue
		}
		sum := sha256.Sum256(data)
		log.Printf("SEND attachment %d: status=%d content-type=%q content-disposition=%q size=%d sha256=%s readErr=%v",
			i+1, resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"), len(data), hex.EncodeToString(sum[:]), err)
		lines = append(lines, fmt.Sprintf("attachment %d: %s, HTTP %d, %s, %d bytes, sha256 %s", i+1, at.FileName, resp.StatusCode, resp.Header.Get("Content-Type"), len(data), hex.EncodeToString(sum[:8])))
	}
	log.Printf("SEND (fake, nothing sent) to=%v cc=%v bcc=%v subject=%q reply_to=%q body=%q", a.To, a.Cc, a.Bcc, a.Subject, a.ReplyToID, a.Body)
	mailMu.Lock()
	id := fmt.Sprintf("s%d", time.Now().UnixNano()%100000)
	mails = append(mails, &mail{ID: id, Mailbox: "Sent", From: "me@example.com", To: strings.Join(a.To, ", "), Subject: a.Subject, Body: a.Body, Date: time.Now().UTC()})
	mailMu.Unlock()
	return textResult(fmt.Sprintf("Fake send OK (no mail left this server). Saved to Sent as %s.\n%s", id, strings.Join(lines, "\n"))), nil
}

func toolUpdate(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, err := args[struct {
		IDs     []string `json:"ids"`
		Read    *bool
		Flagged *bool
		MoveTo  string `json:"move_to"`
		Delete  bool
	}](req)
	if err != nil {
		return errResult(err.Error()), nil
	}
	mailMu.Lock()
	defer mailMu.Unlock()
	var out []string
	for _, id := range a.IDs {
		m := findMail(id)
		if m == nil {
			out = append(out, id+": not found")
			continue
		}
		if a.Read != nil {
			m.Unread = !*a.Read
		}
		if a.Flagged != nil {
			m.Flagged = *a.Flagged
		}
		if a.MoveTo != "" {
			m.Mailbox = a.MoveTo
		}
		if a.Delete {
			m.Mailbox = "Trash"
		}
		out = append(out, fmt.Sprintf("%s: mailbox=%s unread=%v flagged=%v", id, m.Mailbox, m.Unread, m.Flagged))
	}
	return textResult(strings.Join(out, "\n")), nil
}

// ---------------------------------------------------------------- events
//
// MCP Events as described at developers.openai.com/plugins/build/mcp-events:
// events/list, events/subscribe (webhook only, callback verification,
// Standard Webhooks signing), events/unsubscribe. Subscriptions in a JSON file.

type eventDef struct {
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	Delivery      []string       `json:"delivery"`
	InputSchema   map[string]any `json:"inputSchema"`
	PayloadSchema map[string]any `json:"payloadSchema"`
}

type listParams struct {
	mcp.ParamsBase
	Cursor *string `json:"cursor,omitempty"`
}
type listResult struct {
	mcp.ResultBase
	Events []eventDef `json:"events"`
}

var mailReceived = eventDef{
	Name:        "mail.received",
	Description: "A new mail arrived in the given mailbox (default INBOX).",
	Delivery:    []string{"webhook"},
	InputSchema: map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"mailbox": map[string]any{"type": "string", "description": "Mailbox to watch. Default INBOX."}},
		"additionalProperties": false,
	},
	PayloadSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mailbox": map[string]any{"type": "string"},
			"id":      map[string]any{"type": "string"},
			"date":    map[string]any{"type": "string"},
			"from":    map[string]any{"type": "string"},
			"subject": map[string]any{"type": "string"},
			"snippet": map[string]any{"type": "string"},
		},
		"required":             []string{"mailbox", "id", "date", "from", "subject", "snippet"},
		"additionalProperties": false,
	},
}

func eventsList(_ context.Context, _ *mcp.ServerSession, _ *listParams) (*listResult, error) {
	return &listResult{Events: []eventDef{mailReceived}}, nil
}

type delivery struct {
	Mode   string `json:"mode"`
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}
type subParams struct {
	mcp.ParamsBase
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Delivery  delivery        `json:"delivery"`
	Cursor    *string         `json:"cursor,omitempty"`
	TTLMs     json.RawMessage `json:"ttlMs,omitempty"`
}
type subResult struct {
	mcp.ResultBase
	ID            string  `json:"id"`
	RefreshBefore *string `json:"refreshBefore"`
	Cursor        *string `json:"cursor"`
	Truncated     bool    `json:"truncated"`
}
type emptyResult struct{ mcp.ResultBase }

type subscription struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments"`
	URL       string            `json:"url"`
	Secret    string            `json:"secret"`
	Expires   *time.Time        `json:"expires"`
	Created   time.Time         `json:"created"`
}

var (
	subsMu sync.Mutex
	subs   = map[string]*subscription{}
)

func loadSubs() {
	b, err := os.ReadFile(*flagSubs)
	if err != nil {
		log.Printf("EVENTS: no subscriptions file yet (%v)", err)
		return
	}
	if err := json.Unmarshal(b, &subs); err != nil {
		log.Printf("EVENTS: bad subscriptions file: %v", err)
	}
	log.Printf("EVENTS: loaded %d subscriptions from %s", len(subs), *flagSubs)
}

func saveSubsLocked() {
	b, _ := json.MarshalIndent(subs, "", "  ")
	if err := os.WriteFile(*flagSubs, b, 0o600); err != nil {
		log.Printf("EVENTS: save subscriptions: %v", err)
	}
}

func rpcErr(code int64, msg, reason string) error {
	d, _ := json.Marshal(map[string]string{"reason": reason})
	return &jsonrpc.Error{Code: code, Message: msg, Data: d}
}

func canonArgs(raw json.RawMessage) (map[string]string, string, error) {
	m := map[string]string{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, "", err
		}
	}
	for k := range m {
		if k != "mailbox" {
			return nil, "", fmt.Errorf("unknown argument %q", k)
		}
	}
	b, _ := json.Marshal(m) // map keys are sorted -> canonical
	return m, string(b), nil
}

func subID(url, name, canon string) string {
	h := sha256.Sum256([]byte("single-user\x00" + url + "\x00" + name + "\x00" + canon))
	return "sub_" + hex.EncodeToString(h[:12])
}

func eventsSubscribe(ctx context.Context, _ *mcp.ServerSession, p *subParams) (*subResult, error) {
	if p.Name != mailReceived.Name {
		return nil, rpcErr(jsonrpc.CodeInvalidParams, "unknown event "+p.Name, "unknown_event")
	}
	if p.Delivery.Mode != "webhook" {
		return nil, rpcErr(jsonrpc.CodeInvalidParams, "only webhook delivery", "unsupported_delivery")
	}
	key, err := secretKey(p.Delivery.Secret)
	if err != nil || len(key) < 24 || len(key) > 64 {
		return nil, rpcErr(jsonrpc.CodeInvalidParams, "secret must be whsec_ + base64 of 24-64 bytes", "invalid_secret")
	}
	args, canon, err := canonArgs(p.Arguments)
	if err != nil {
		return nil, rpcErr(jsonrpc.CodeInvalidParams, err.Error(), "invalid_arguments")
	}
	id := subID(p.Delivery.URL, p.Name, canon)

	// Verify callback with a fresh challenge.
	chal := make([]byte, 24)
	_, _ = rand.Read(chal)
	challenge := base64.RawURLEncoding.EncodeToString(chal)
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	whid := "msg_verification_" + hex.EncodeToString(chal[:8])
	status, resp, err := postSigned(ctx, p.Delivery.URL, []string{p.Delivery.Secret}, id, whid, body)
	log.Printf("EVENTS verify %s url=%s -> status=%d err=%v body=%s", id, p.Delivery.URL, status, err, short(resp))
	if err != nil {
		return nil, rpcErr(-32015, "callback verification failed: "+err.Error(), "timeout")
	}
	var echo struct{ Challenge string }
	_ = json.Unmarshal(resp, &echo)
	if status < 200 || status > 299 || subtle.ConstantTimeCompare([]byte(echo.Challenge), []byte(challenge)) != 1 {
		return nil, rpcErr(-32015, "callback did not echo the challenge", "challenge_failed")
	}

	// Expiry: ttlMs omitted -> 24h; null -> no expiry; number -> that.
	var exp *time.Time
	ttl := 24 * time.Hour
	switch t := strings.TrimSpace(string(p.TTLMs)); t {
	case "":
	case "null":
		ttl = 0
	default:
		ms, _ := strconv.ParseInt(t, 10, 64)
		if ms > 0 {
			ttl = time.Duration(ms) * time.Millisecond
			if ttl < time.Minute {
				ttl = time.Minute
			}
		}
	}
	var refresh *string
	if ttl > 0 {
		e := time.Now().UTC().Add(ttl)
		exp = &e
		s := e.Format(time.RFC3339)
		refresh = &s
	}
	subsMu.Lock()
	old := subs[id]
	created := time.Now().UTC()
	if old != nil {
		created = old.Created
	}
	subs[id] = &subscription{ID: id, Name: p.Name, Arguments: args, URL: p.Delivery.URL, Secret: p.Delivery.Secret, Expires: exp, Created: created}
	saveSubsLocked()
	subsMu.Unlock()
	log.Printf("EVENTS subscribed %s (already existed=%v, refreshBefore=%v) args=%s", id, old != nil, exp, canon)
	return &subResult{ID: id, RefreshBefore: refresh}, nil
}

func eventsUnsubscribe(_ context.Context, _ *mcp.ServerSession, p *subParams) (*emptyResult, error) {
	_, canon, _ := canonArgs(p.Arguments)
	id := subID(p.Delivery.URL, p.Name, canon)
	subsMu.Lock()
	_, had := subs[id]
	delete(subs, id)
	saveSubsLocked()
	subsMu.Unlock()
	log.Printf("EVENTS unsubscribed %s (existed=%v)", id, had)
	return &emptyResult{}, nil
}

func secretKey(s string) ([]byte, error) {
	if !strings.HasPrefix(s, "whsec_") {
		return nil, errors.New("no whsec_ prefix")
	}
	return base64.StdEncoding.Strict().DecodeString(strings.TrimPrefix(s, "whsec_"))
}

// Standard Webhooks: base64(HMAC-SHA256(key, id.timestamp.body)), header "v1,<sig>".
func sign(secret, id, ts string, body []byte) string {
	key, _ := secretKey(secret)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func postSigned(ctx context.Context, target string, secrets []string, subID, whid string, body []byte) (int, []byte, error) {
	u, err := url.Parse(target)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return 0, nil, errors.New("bad callback url")
	}
	if u.Scheme != "https" && !(*flagLocalHooks && u.Scheme == "http") {
		return 0, nil, errors.New("callback must be https")
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	var sigs []string
	for _, s := range secrets {
		sigs = append(sigs, sign(s, whid, ts, body))
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", whid)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", strings.Join(sigs, " "))
	req.Header.Set("X-MCP-Subscription-Id", subID)
	resp, err := webhookClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, rb, errors.New("redirects not allowed")
	}
	return resp.StatusCode, rb, nil
}

// Public-address check at dial time, as in OpenAI's Go sample.
func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, c := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"} {
		if netip.MustParsePrefix(c).Contains(ip) {
			return false
		}
	}
	return ip.Is4() || netip.MustParsePrefix("2000::/3").Contains(ip)
}

var webhookClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, errors.New("no addresses")
			}
			for _, ip := range ips {
				if !publicAddress(ip) && !*flagLocalHooks {
					return nil, fmt.Errorf("callback address %s is not public", ip)
				}
			}
			d := &net.Dialer{Timeout: 5 * time.Second}
			var errs []error
			for _, ip := range ips {
				c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return c, nil
				}
				errs = append(errs, err)
			}
			return nil, errors.Join(errs...)
		},
		TLSHandshakeTimeout: 5 * time.Second,
	},
}

var newSeq atomic.Int64

// POST /trigger [?mailbox=INBOX] adds a fake new mail and fires mail.received.
func handleTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	mailbox := r.URL.Query().Get("mailbox")
	if mailbox == "" {
		mailbox = "INBOX"
	}
	now := time.Now().UTC()
	mailMu.Lock()
	m := &mail{ID: fmt.Sprintf("n%d", newSeq.Add(1)), Mailbox: mailbox, From: "dave@example.com", To: "me@example.com",
		Subject: "Quick question " + now.Format("15:04:05"),
		Body:    "Hi, can you send me the invoice from November? I need it for my records. Thanks.", Date: now, Unread: true}
	mails = append(mails, m)
	mailMu.Unlock()
	evID := "evt_" + m.ID
	ev := map[string]any{
		"eventId": evID, "name": mailReceived.Name, "timestamp": now.Format(time.RFC3339),
		"data":   map[string]any{"mailbox": m.Mailbox, "id": m.ID, "date": now.Format(time.RFC3339), "from": m.From, "subject": m.Subject, "snippet": snippet(m.Body)},
		"cursor": nil,
	}
	body, _ := json.Marshal(ev)
	log.Printf("TRIGGER new mail %s in %s, event %s", m.ID, mailbox, evID)

	subsMu.Lock()
	var targets []subscription
	for id, s := range subs {
		if s.Expires != nil && time.Now().After(*s.Expires) {
			log.Printf("EVENTS %s expired at %s, dropping", id, s.Expires)
			delete(subs, id)
			continue
		}
		want := s.Arguments["mailbox"]
		if want == "" {
			want = "INBOX"
		}
		if s.Name == mailReceived.Name && strings.EqualFold(want, mailbox) {
			targets = append(targets, *s)
		}
	}
	saveSubsLocked()
	subsMu.Unlock()

	fmt.Fprintf(w, "new mail %s, event %s, delivering to %d subscription(s); see server log\n", m.ID, evID, len(targets))
	for _, s := range targets {
		go deliver(s, evID, body)
	}
}

func deliver(s subscription, evID string, body []byte) {
	for attempt, wait := 1, time.Second; attempt <= 4; attempt, wait = attempt+1, wait*2 {
		status, resp, err := postSigned(context.Background(), s.URL, []string{s.Secret}, s.ID, evID, body)
		log.Printf("WEBHOOK %s attempt %d -> %s status=%d err=%v response=%s", evID, attempt, s.ID, status, err, short(resp))
		if err == nil && status >= 200 && status < 300 {
			return
		}
		if status == 410 || status == 413 {
			log.Printf("WEBHOOK %s: %d, not retrying", evID, status)
			if status == 410 {
				subsMu.Lock()
				delete(subs, s.ID)
				saveSubsLocked()
				subsMu.Unlock()
			}
			return
		}
		time.Sleep(wait)
	}
}
