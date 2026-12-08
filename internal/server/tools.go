// Package server is the MCP server: the four tools, the HTTP listener for the
// CLI and the embedded OpenAI tunnel client.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/djosh34/simple-imap-mcp/internal/events"
	"github.com/djosh34/simple-imap-mcp/internal/mail"
)

// MaxResultBytes is the largest tool result, as JSON, that fits through the
// OpenAI tunnel: 10 MiB per message, less room for the envelope around it.
const MaxResultBytes = 10<<20 - 64<<10

type Server struct {
	account            *mail.Account
	events             *events.Events // nil: no MCP Events
	maxAttachmentBytes int64
	httpClient         *http.Client // downloads ChatGPT file attachments
}

// New returns the server. ev adds MCP Events for new mail; it may be nil.
func New(account *mail.Account, ev *events.Events, maxAttachmentBytes int64) *Server {
	return &Server{
		account:            account,
		events:             ev,
		maxAttachmentBytes: maxAttachmentBytes,
		httpClient: &http.Client{
			Timeout: 60 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Scheme != "https" {
					return errors.New("redirect to a URL that is not https")
				}
				if len(via) >= 10 {
					return errors.New("too many redirects")
				}
				return nil
			},
		},
	}
}

// MCP returns a new MCP server with the four tools. withEvents adds the
// events methods when the server has events; only the tunnel, where
// ChatGPT connects, gets them.
func (s *Server) MCP(withEvents bool) (*mcp.Server, error) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "simple-imap-mcp", Version: "0.1.0"}, nil)
	srv.AddReceivingMiddleware(logCalls)
	srv.AddTool(searchTool, s.search)
	srv.AddTool(readTool, s.read)
	srv.AddTool(sendTool, s.send)
	srv.AddTool(updateTool, s.update)
	if withEvents && s.events != nil {
		if err := s.events.Register(srv); err != nil {
			return nil, err
		}
	}
	return srv, nil
}

// logCalls logs each tool call's name, duration and outcome, never its arguments.
func logCalls(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		start := time.Now()
		res, err := next(ctx, method, req)
		if call, ok := req.(*mcp.CallToolRequest); ok {
			failed := err != nil
			if r, ok := res.(*mcp.CallToolResult); ok && r.IsError {
				failed = true
			}
			log.Printf("tool %s took %s, failed=%v", call.Params.Name, time.Since(start).Round(time.Millisecond), failed)
		}
		return res, err
	}
}

type object = map[string]any

func ptr[T any](v T) *T { return &v }

var searchTool = &mcp.Tool{
	Name: "search",
	Description: "Search or list mail in one mailbox. All filters are optional and combine with AND. " +
		"Returns newest first: id, date, from, subject, unread, attachment count and the first two sentences. " +
		"Does not mark mail read.",
	Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	InputSchema: object{
		"type": "object",
		"properties": object{
			"mailbox": object{"type": "string", "description": "Mailbox name, default INBOX."},
			"from":    object{"type": "string", "description": "Text in the From header."},
			"to":      object{"type": "string", "description": "Text in the To header."},
			"subject": object{"type": "string", "description": "Text in the subject."},
			"text":    object{"type": "string", "description": "Text anywhere in the headers or body."},
			"since":   object{"type": "string", "description": "Date YYYY-MM-DD, inclusive."},
			"before":  object{"type": "string", "description": "Date YYYY-MM-DD, exclusive."},
			"unread":  object{"type": "boolean", "description": "true: only unread. false: only read. Omit for both."},
			"limit":   object{"type": "integer", "minimum": 1, "description": "Most rows to return, default 20."},
		},
		"additionalProperties": false,
	},
}

func (s *Server) search(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in struct {
		Mailbox string `json:"mailbox"`
		From    string `json:"from"`
		To      string `json:"to"`
		Subject string `json:"subject"`
		Text    string `json:"text"`
		Since   string `json:"since"`
		Before  string `json:"before"`
		Unread  *bool  `json:"unread"`
		Limit   int    `json:"limit"`
	}
	if err := decode(req, &in); err != nil {
		return errorResult(err), nil
	}
	q := mail.Query{Mailbox: in.Mailbox, From: in.From, To: in.To, Subject: in.Subject, Text: in.Text, Unread: in.Unread, Limit: in.Limit}
	if q.Mailbox == "" {
		q.Mailbox = "INBOX"
	}
	if q.Limit <= 0 {
		q.Limit = 20
	}
	var err error
	if q.Since, err = parseDate("since", in.Since); err != nil {
		return errorResult(err), nil
	}
	if q.Before, err = parseDate("before", in.Before); err != nil {
		return errorResult(err), nil
	}
	rows, err := s.account.Search(ctx, q)
	if err != nil {
		return errorResult(err), nil
	}
	return jsonResult(struct {
		Mailbox string     `json:"mailbox"`
		Count   int        `json:"count"`
		Mails   []mail.Row `json:"mails"`
	}{q.Mailbox, len(rows), rows})
}

var readTool = &mcp.Tool{
	Name: "read",
	Description: "Read one mail by id and mark it read. " +
		"format clean (default): header details, the attachment list and the text (the plain-text part, else the HTML converted to text). " +
		"html: the decoded HTML part. raw: the full message source. " +
		"attachment N (from the list, 1-based) returns that attachment instead: an image as an image, any other file as an embedded file.",
	Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	InputSchema: object{
		"type": "object",
		"properties": object{
			"id":         object{"type": "string", "description": "Mail id from search."},
			"format":     object{"type": "string", "enum": []string{"clean", "html", "raw"}},
			"attachment": object{"type": "integer", "minimum": 1},
		},
		"required":             []string{"id"},
		"additionalProperties": false,
	},
}

func (s *Server) read(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in struct {
		ID         string `json:"id"`
		Format     string `json:"format"`
		Attachment int    `json:"attachment"`
	}
	if err := decode(req, &in); err != nil {
		return errorResult(err), nil
	}
	id, err := mail.ParseID(in.ID)
	if err != nil {
		return errorResult(err), nil
	}
	switch in.Format {
	case "", "clean", "html", "raw":
	default:
		return errorResult(fmt.Errorf("format must be clean, html or raw, not %q", in.Format)), nil
	}
	raw, err := s.account.Read(ctx, id)
	if err != nil {
		return errorResult(err), nil
	}
	if in.Format == "raw" && in.Attachment == 0 {
		return limited(rawResult(id, raw))
	}
	m, err := mail.Parse(raw)
	if err != nil {
		return errorResult(err), nil
	}
	switch {
	case in.Attachment > 0:
		return limited(attachmentResult(id, m, in.Attachment))
	case in.Format == "html":
		if m.HTMLErr != nil {
			return errorResult(fmt.Errorf("mail %s: %w", id, m.HTMLErr)), nil
		}
		if m.HTML == "" {
			return errorResult(fmt.Errorf("mail %s has no HTML part", id)), nil
		}
		return limited(textResult(m.HTML), nil)
	default:
		return limited(textResult(m.Clean(id)), nil)
	}
}

// rawResult returns the source as text when it is valid UTF-8, else as an
// embedded message/rfc822 blob, so 8-bit mail keeps its exact bytes.
func rawResult(id mail.ID, raw []byte) (*mcp.CallToolResult, error) {
	if utf8.Valid(raw) {
		return textResult(string(raw)), nil
	}
	return &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: fmt.Sprintf("Source of mail %s (%d bytes, not UTF-8, so sent as a file).", id, len(raw))},
		&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: mailURI(id, "source.eml"), MIMEType: "message/rfc822", Blob: raw}},
	}}, nil
}

func attachmentResult(id mail.ID, m *mail.Message, n int) (*mcp.CallToolResult, error) {
	if n > len(m.Attachments) {
		return errorResult(fmt.Errorf("mail %s has %d attachments", id, len(m.Attachments))), nil
	}
	a := m.Attachments[n-1]
	if a.Err != nil {
		return errorResult(fmt.Errorf("attachment %d of mail %s: %w", n, id, a.Err)), nil
	}
	label := &mcp.TextContent{Text: fmt.Sprintf("Attachment %d of mail %s: %s (%s, %d bytes)", n, id, a.Name, a.Type, len(a.Data))}
	var body mcp.Content
	if strings.HasPrefix(a.Type, "image/") {
		body = &mcp.ImageContent{Data: a.Data, MIMEType: a.Type}
	} else {
		name := a.Name
		if name == "" {
			name = "attachment-" + strconv.Itoa(n)
		}
		body = &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: mailURI(id, name), MIMEType: a.Type, Blob: a.Data}}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{label, body}}, nil
}

func mailURI(id mail.ID, name string) string {
	return "mail:" + url.PathEscape(id.String()) + "/" + url.PathEscape(name)
}

// limited turns a result that does not fit through the tunnel into an error with its size.
func limited(r *mcp.CallToolResult, err error) (*mcp.CallToolResult, error) {
	if err != nil || r.IsError {
		return r, err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxResultBytes {
		return errorResult(fmt.Errorf("result is %d bytes encoded, over the %d byte limit of the tunnel", len(b), MaxResultBytes)), nil
	}
	return r, nil
}

// fileObject is OpenAI's schema for a file the user gives ChatGPT.
var fileObject = object{
	"type": "object",
	"properties": object{
		"download_url": object{"type": "string"},
		"file_id":      object{"type": "string"},
		"mime_type":    object{"type": "string"},
		"file_name":    object{"type": "string"},
	},
	"required":             []string{"download_url", "file_id"},
	"additionalProperties": false,
}

var stringList = object{"type": "array", "items": object{"type": "string"}}

var sendTool = &mcp.Tool{
	Name: "send",
	Description: "Send a plain-text mail from the account's address and save a copy in Sent. " +
		"reply_to_id makes it a reply to that mail (sets In-Reply-To and References; the original is not quoted). " +
		"attachments: files the user gave you. inline_attachments: file bytes as base64, for clients without file support.",
	Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
	Meta:        mcp.Meta{"openai/fileParams": []string{"attachments"}},
	InputSchema: object{
		"type": "object",
		"properties": object{
			"to":          stringList,
			"cc":          stringList,
			"bcc":         stringList,
			"subject":     object{"type": "string"},
			"body":        object{"type": "string", "description": "Plain text only."},
			"reply_to_id": object{"type": "string", "description": "Id of the mail this replies to."},
			"attachments": object{"type": "array", "items": fileObject},
			"inline_attachments": object{"type": "array", "items": object{
				"type": "object",
				"properties": object{
					"file_name":      object{"type": "string"},
					"mime_type":      object{"type": "string"},
					"content_base64": object{"type": "string", "contentEncoding": "base64"},
				},
				"required":             []string{"file_name", "content_base64"},
				"additionalProperties": false,
			}},
		},
		"required":             []string{"to", "subject", "body"},
		"additionalProperties": false,
	},
}

type fileParam struct {
	DownloadURL string `json:"download_url"`
	FileID      string `json:"file_id"`
	MimeType    string `json:"mime_type"`
	FileName    string `json:"file_name"`
}

type inlineFile struct {
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	Content  []byte `json:"content_base64"` // encoding/json decodes base64 into []byte
}

func (s *Server) send(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in struct {
		To                []string     `json:"to"`
		Cc                []string     `json:"cc"`
		Bcc               []string     `json:"bcc"`
		Subject           string       `json:"subject"`
		Body              string       `json:"body"`
		ReplyToID         string       `json:"reply_to_id"`
		Attachments       []fileParam  `json:"attachments"`
		InlineAttachments []inlineFile `json:"inline_attachments"`
	}
	if err := decode(req, &in); err != nil {
		return errorResult(err), nil
	}
	out := mail.Outgoing{To: in.To, Cc: in.Cc, Bcc: in.Bcc, Subject: in.Subject, Body: in.Body}
	if in.ReplyToID != "" {
		id, err := mail.ParseID(in.ReplyToID)
		if err != nil {
			return errorResult(err), nil
		}
		out.ReplyTo = &id
	}
	budget := s.maxAttachmentBytes
	for _, f := range in.InlineAttachments {
		budget -= int64(len(f.Content))
		if budget < 0 {
			return errorResult(fmt.Errorf("attachments are over the %d byte limit per send", s.maxAttachmentBytes)), nil
		}
		out.Attachments = append(out.Attachments, mail.Attachment{Name: f.FileName, Type: mediaType(f.MimeType), Data: f.Content})
	}
	for i, f := range in.Attachments {
		a, err := s.download(ctx, f, i+1, &budget)
		if err != nil {
			return errorResult(err), nil
		}
		out.Attachments = append(out.Attachments, a)
	}

	sent, err := s.account.Send(ctx, out)
	var unsure *mail.UnsureError
	if errors.As(err, &unsure) {
		return errorResult(fmt.Errorf("the mail may have been sent, message id %s: %w. Check that it did not arrive before sending it again", unsure.MessageID, unsure.Err)), nil
	}
	if err != nil {
		return errorResult(fmt.Errorf("not sent: %w", err)), nil
	}
	var res *mcp.CallToolResult
	structured := sendOutput{MessageID: sent.MessageID, SentID: sent.SentID}
	switch {
	case sent.CopyErr != nil:
		structured.SentCopyError = sent.CopyErr.Error()
		res = textResult(fmt.Sprintf("Sent, message id %s. Saving the copy to Sent failed: %v. The mail did go out; do not send it again.", sent.MessageID, sent.CopyErr))
	case sent.SentID != "":
		res = textResult(fmt.Sprintf("Sent, message id %s. Copy saved as %s.", sent.MessageID, sent.SentID))
	default:
		res = textResult(fmt.Sprintf("Sent, message id %s.", sent.MessageID))
	}
	res.StructuredContent = structured
	return res, nil
}

// sendOutput is the result of send as JSON, which the CLI prints.
type sendOutput struct {
	MessageID     string `json:"message_id"`
	SentID        string `json:"sent_id,omitempty"`
	SentCopyError string `json:"sent_copy_error,omitempty"`
}

// download fetches one ChatGPT file and stops reading once the budget is spent.
func (s *Server) download(ctx context.Context, f fileParam, n int, budget *int64) (mail.Attachment, error) {
	fail := func(err error) (mail.Attachment, error) {
		return mail.Attachment{}, fmt.Errorf("attachment %d (%s): %w", n, f.FileName, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.DownloadURL, nil)
	if err != nil {
		return fail(err)
	}
	if req.URL.Scheme != "https" {
		return fail(errors.New("download_url must be https"))
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		// The error includes the URL, whose query may hold a token: drop it.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return fail(fmt.Errorf("download: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("download: HTTP %d", resp.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, *budget+1))
	if err != nil {
		return fail(fmt.Errorf("download: %w", err))
	}
	if int64(len(data)) > *budget {
		return fail(fmt.Errorf("attachments are over the %d byte limit per send; download stopped", s.maxAttachmentBytes))
	}
	*budget -= int64(len(data))
	name := orDefault(f.FileName, "attachment-"+strconv.Itoa(n))
	typ := mediaType(orDefault(f.MimeType, resp.Header.Get("Content-Type")))
	return mail.Attachment{Name: name, Type: typ, Data: data}, nil
}

var updateTool = &mcp.Tool{
	Name: "update",
	Description: "Change one or more mails by id: mark read or unread, flag or unflag, move to a mailbox, or delete (moves to Trash). " +
		"Returns the new ids of moved mail when the server reports them.",
	Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: ptr(true), OpenWorldHint: ptr(false)},
	InputSchema: object{
		"type": "object",
		"properties": object{
			"ids":     object{"type": "array", "items": object{"type": "string"}, "minItems": 1},
			"read":    object{"type": "boolean"},
			"flagged": object{"type": "boolean"},
			"move_to": object{"type": "string", "description": "Mailbox to move the mail to."},
			"delete":  object{"type": "boolean", "description": "true moves the mail to Trash."},
		},
		"required":             []string{"ids"},
		"additionalProperties": false,
	},
}

func (s *Server) update(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in struct {
		IDs     []string `json:"ids"`
		Read    *bool    `json:"read"`
		Flagged *bool    `json:"flagged"`
		MoveTo  string   `json:"move_to"`
		Delete  bool     `json:"delete"`
	}
	if err := decode(req, &in); err != nil {
		return errorResult(err), nil
	}
	if len(in.IDs) == 0 {
		return errorResult(errors.New("ids is empty")), nil
	}
	ids := make([]mail.ID, len(in.IDs))
	for i, s := range in.IDs {
		id, err := mail.ParseID(s)
		if err != nil {
			return errorResult(err), nil
		}
		ids[i] = id
	}
	moved, err := s.account.Update(ctx, ids, mail.Change{Read: in.Read, Flagged: in.Flagged, MoveTo: in.MoveTo, Delete: in.Delete})
	if err != nil {
		if len(moved) > 0 {
			b, jerr := json.Marshal(moved)
			if jerr != nil {
				return nil, jerr
			}
			err = fmt.Errorf("%w (already moved: %s)", err, b)
		}
		return errorResult(err), nil
	}
	return jsonResult(struct {
		Updated int          `json:"updated"`
		Moved   []mail.Moved `json:"moved,omitempty"`
	}{len(ids), moved})
}

// decode reads the tool arguments strictly: an unknown field is an error.
func decode(req *mcp.CallToolRequest, v any) error {
	args := req.Params.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad arguments: %w", err)
	}
	return nil
}

func parseDate(field, s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must be YYYY-MM-DD, not %q", field, s)
	}
	return t, nil
}

// mediaType cleans a Content-Type such as "text/calendar; method=REQUEST",
// or gives application/octet-stream when it is missing or invalid.
func mediaType(contentType string) string {
	t, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.Contains(t, "/") {
		return "application/octet-stream"
	}
	return mime.FormatMediaType(t, params)
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func jsonResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return limited(textResult(string(b)), nil)
}

func errorResult(err error) *mcp.CallToolResult {
	r := textResult(err.Error())
	r.IsError = true
	return r
}
