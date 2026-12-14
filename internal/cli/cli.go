// Package cli is the command line client. It is an MCP client of a running
// server's HTTP listener and calls the same four tools as ChatGPT:
//
//	simple-imap-mcp search --from alice --limit 2
//	simple-imap-mcp read INBOX/1700000000/4821 --attachment 1 > q4.xlsx
//	simple-imap-mcp send --to bob@example.com --subject Invoice --body "Hi Bob" --attach ./invoice.pdf
//	simple-imap-mcp update INBOX/1700000000/4821 --read --move-to Archive
//
// It reads listen and token_file from the server's config file:
// ~/.config/simple-imap-mcp/config.yaml, or the file given with --config
// before or after the command. A listener on all addresses, such as
// 0.0.0.0:8765, is called on 127.0.0.1.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/djosh34/simple-imap-mcp/internal/config"
)

// Commands are the CLI subcommands.
var Commands = []string{"search", "read", "send", "update"}

// timeout is how long one command may take, from connecting to the last
// byte of the answer.
var timeout = 2 * time.Minute

// IsCommand reports whether args, without the program name, run the CLI:
// a command, maybe after --config PATH.
func IsCommand(args []string) bool {
	_, rest := splitConfig(args)
	return len(rest) > 0 && slices.Contains(Commands, rest[0])
}

// splitConfig splits a --config flag given before the command off args.
func splitConfig(args []string) (flagArgs, rest []string) {
	if len(args) == 0 {
		return nil, args
	}
	switch a := args[0]; {
	case strings.HasPrefix(a, "-config=") || strings.HasPrefix(a, "--config="):
		return args[:1], args[1:]
	case (a == "-config" || a == "--config") && len(args) > 1:
		return args[:2], args[2:]
	}
	return nil, args
}

// Run runs one subcommand with its arguments, args[0] being the subcommand.
// Results go to stdout as JSON; an attachment or raw source goes to stdout
// as bytes. It returns the exit code.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	err := run(ctx, args, stdin, stdout, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var usage usageError
	if errors.As(err, &usage) {
		fmt.Fprintln(stderr, "simple-imap-mcp:", err)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "simple-imap-mcp:", err)
		return 1
	}
	return 0
}

type usageError struct{ error }

func usagef(format string, a ...any) error { return usageError{fmt.Errorf(format, a...)} }

// list is a flag that may be given more than once.
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	// Move a --config before the command to after it, where the flag set
	// of the command reads it.
	configArgs, args := splitConfig(args)
	if len(args) == 0 {
		return usagef("want a command: %s", strings.Join(Commands, ", "))
	}
	args = slices.Concat(args[:1], configArgs, args[1:])
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "the server's config file, default ~/.config/simple-imap-mcp/config.yaml")

	var tool string
	var build func(pos []string) (map[string]any, error)
	var output func(*mcp.CallToolResult) error
	switch args[0] {
	case "search":
		tool, build = "search", searchFlags(fs)
		output = func(r *mcp.CallToolResult) error { return writeSearch(stdout, r) }
	case "read":
		var raw func() bool
		tool = "read"
		build, raw = readFlags(fs)
		output = func(r *mcp.CallToolResult) error {
			if raw() {
				return writeBytes(stdout, r)
			}
			return writeJSON(stdout, r)
		}
	case "send":
		tool, build = "send", sendFlags(fs, stdin)
	case "update":
		tool, build = "update", updateFlags(fs)
		output = func(r *mcp.CallToolResult) error { return writeUpdate(stdout, r) }
	default:
		return usagef("unknown command %q: want %s", args[0], strings.Join(Commands, ", "))
	}
	if output == nil {
		output = func(r *mcp.CallToolResult) error { return writeJSON(stdout, r) }
	}
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	toolArgs, err := build(pos)
	if err != nil {
		return err
	}
	if *configPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("no --config and no home directory: %w", err)
		}
		*configPath = filepath.Join(home, ".config", "simple-imap-mcp", "config.yaml")
	}
	cfg, err := config.LoadClient(*configPath)
	if err != nil {
		return err
	}
	res, err := call(ctx, cfg, tool, toolArgs)
	if err != nil {
		return err
	}
	if res.IsError {
		return errors.New(text(res))
	}
	return output(res)
}

// parse reads flags and positional arguments in any order, so that
// "read ID --attachment 1" works.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usageError{err}
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func searchFlags(fs *flag.FlagSet) func([]string) (map[string]any, error) {
	mailbox := fs.String("mailbox", "", "mailbox, default INBOX")
	from := fs.String("from", "", "text in From")
	to := fs.String("to", "", "text in To")
	subject := fs.String("subject", "", "text in the subject")
	text := fs.String("text", "", "text anywhere in the mail")
	since := fs.String("since", "", "date YYYY-MM-DD, inclusive")
	before := fs.String("before", "", "date YYYY-MM-DD, exclusive")
	unread := fs.Bool("unread", false, "only unread mail")
	read := fs.Bool("read", false, "only read mail")
	limit := fs.Int("limit", 0, "most rows, default 20")
	return func(pos []string) (map[string]any, error) {
		if len(pos) > 0 {
			return nil, usagef("search takes no arguments, only flags")
		}
		if *unread && *read {
			return nil, usagef("--unread and --read exclude each other")
		}
		a := map[string]any{}
		setString(a, "mailbox", *mailbox)
		setString(a, "from", *from)
		setString(a, "to", *to)
		setString(a, "subject", *subject)
		setString(a, "text", *text)
		setString(a, "since", *since)
		setString(a, "before", *before)
		if *unread || *read {
			a["unread"] = *unread
		}
		if *limit != 0 {
			a["limit"] = *limit
		}
		return a, nil
	}
}

// readFlags also returns whether the result is bytes for stdout.
func readFlags(fs *flag.FlagSet) (func([]string) (map[string]any, error), func() bool) {
	format := fs.String("format", "", "clean (default), html or raw; raw writes the message source to stdout")
	attachment := fs.Int("attachment", 0, "write attachment N (1-based) to stdout")
	build := func(pos []string) (map[string]any, error) {
		if len(pos) != 1 {
			return nil, usagef("read takes one mail id")
		}
		a := map[string]any{"id": pos[0]}
		setString(a, "format", *format)
		if *attachment != 0 {
			a["attachment"] = *attachment
		}
		return a, nil
	}
	return build, func() bool { return *attachment != 0 || *format == "raw" }
}

func sendFlags(fs *flag.FlagSet, stdin io.Reader) func([]string) (map[string]any, error) {
	var to, cc, bcc, attach list
	fs.Var(&to, "to", "recipient; repeat for more")
	fs.Var(&cc, "cc", "cc recipient; repeat for more")
	fs.Var(&bcc, "bcc", "bcc recipient; repeat for more")
	subject := fs.String("subject", "", "subject")
	body := fs.String("body", "", "plain-text body")
	bodyFile := fs.String("body-file", "", "file with the body; - is stdin")
	replyTo := fs.String("reply-to", "", "id of the mail this replies to")
	fs.Var(&attach, "attach", "file to attach; repeat for more")
	return func(pos []string) (map[string]any, error) {
		if len(pos) > 0 {
			return nil, usagef("send takes no arguments, only flags")
		}
		if len(to) == 0 {
			return nil, usagef("send needs --to")
		}
		if *body != "" && *bodyFile != "" {
			return nil, usagef("--body and --body-file exclude each other")
		}
		text := *body
		if *bodyFile != "" {
			var b []byte
			var err error
			if *bodyFile == "-" {
				b, err = io.ReadAll(stdin)
			} else {
				b, err = os.ReadFile(*bodyFile)
			}
			if err != nil {
				return nil, fmt.Errorf("body: %w", err)
			}
			text = string(b)
		}
		a := map[string]any{"to": []string(to), "subject": *subject, "body": text}
		if len(cc) > 0 {
			a["cc"] = []string(cc)
		}
		if len(bcc) > 0 {
			a["bcc"] = []string(bcc)
		}
		setString(a, "reply_to_id", *replyTo)
		var files []map[string]any
		for _, path := range attach {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("attach: %w", err)
			}
			f := map[string]any{"file_name": filepath.Base(path), "content_base64": data} // []byte is base64 in JSON
			if t := mime.TypeByExtension(filepath.Ext(path)); t != "" {
				f["mime_type"] = t
			}
			files = append(files, f)
		}
		if files != nil {
			a["inline_attachments"] = files
		}
		return a, nil
	}
}

func updateFlags(fs *flag.FlagSet) func([]string) (map[string]any, error) {
	read := fs.Bool("read", false, "mark read")
	unread := fs.Bool("unread", false, "mark unread")
	flagged := fs.Bool("flag", false, "flag")
	unflag := fs.Bool("unflag", false, "remove the flag")
	moveTo := fs.String("move-to", "", "mailbox to move the mail to")
	del := fs.Bool("delete", false, "move the mail to Trash")
	return func(pos []string) (map[string]any, error) {
		if len(pos) == 0 {
			return nil, usagef("update takes one or more mail ids")
		}
		if *read && *unread {
			return nil, usagef("--read and --unread exclude each other")
		}
		if *flagged && *unflag {
			return nil, usagef("--flag and --unflag exclude each other")
		}
		a := map[string]any{"ids": pos}
		if *read || *unread {
			a["read"] = *read
		}
		if *flagged || *unflag {
			a["flagged"] = *flagged
		}
		setString(a, "move_to", *moveTo)
		if *del {
			a["delete"] = true
		}
		return a, nil
	}
}

func setString(a map[string]any, key, v string) {
	if v != "" {
		a[key] = v
	}
}

// bearer adds the token to every request.
type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// endpoint is the URL of the listener at listen. A listener on all
// addresses is called on loopback.
func endpoint(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("listen %q: %w", listen, err)
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/mcp", nil
}

func call(ctx context.Context, cfg *config.Client, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	b, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return nil, fmt.Errorf("token file %s is empty", cfg.TokenFile)
	}
	ep, err := endpoint(cfg.Listen)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := callTool(ctx, ep, token, tool, args)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("%s: no answer from %s within %v", tool, ep, timeout)
	}
	return res, err
}

func callTool(ctx context.Context, ep, token, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "simple-imap-mcp-cli", Version: "0.1.1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: ep,
		HTTPClient: &http.Client{
			Transport: bearer{token},
			// The token goes on every request, so never follow a redirect.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", ep, err)
	}
	defer cs.Close()
	return cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
}

func text(r *mcp.CallToolResult) string {
	var parts []string
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// writeJSON prints the structured result, or the text when it is JSON
// already, or else the text as {"text": ...}.
func writeJSON(w io.Writer, r *mcp.CallToolResult) error {
	t := text(r)
	switch {
	case r.StructuredContent != nil:
		return printJSON(w, r.StructuredContent)
	case json.Valid([]byte(t)):
		_, err := fmt.Fprintf(w, "%s\n", t)
		return err
	default:
		return printJSON(w, map[string]string{"text": t})
	}
}

// writeSearch prints the rows of a search as a JSON array.
func writeSearch(w io.Writer, r *mcp.CallToolResult) error {
	var res struct {
		Mails []json.RawMessage `json:"mails"`
	}
	if err := json.Unmarshal([]byte(text(r)), &res); err != nil {
		return fmt.Errorf("search result: %w", err)
	}
	if res.Mails == nil {
		res.Mails = []json.RawMessage{}
	}
	return printJSON(w, res.Mails)
}

// writeUpdate prints {"ids": {old id: new id}} for moved mail. The new id
// is null when the server did not report it.
func writeUpdate(w io.Writer, r *mcp.CallToolResult) error {
	var res struct {
		Moved []struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"moved"`
	}
	if err := json.Unmarshal([]byte(text(r)), &res); err != nil {
		return fmt.Errorf("update result: %w", err)
	}
	ids := map[string]*string{}
	for _, m := range res.Moved {
		ids[m.From] = nil
		if m.To != "" {
			ids[m.From] = &m.To
		}
	}
	return printJSON(w, map[string]any{"ids": ids})
}

func printJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", b)
	return err
}

// writeBytes writes the file in the result: an image, an embedded file, or
// the message source as text.
func writeBytes(w io.Writer, r *mcp.CallToolResult) error {
	for _, c := range r.Content {
		switch c := c.(type) {
		case *mcp.ImageContent:
			_, err := w.Write(c.Data)
			return err
		case *mcp.EmbeddedResource:
			if c.Resource != nil {
				_, err := w.Write(c.Resource.Blob)
				return err
			}
		}
	}
	_, err := io.WriteString(w, text(r))
	return err
}
