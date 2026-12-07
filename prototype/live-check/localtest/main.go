// Local check of the live-check server over loopback HTTP. Start the server with
//
//	go run . -allow-local-callbacks
//
// then run: go run ./localtest
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const base = "http://127.0.0.1:8765"

type listParams struct{ mcp.ParamsBase }
type listResult struct {
	mcp.ResultBase
	Events []map[string]any `json:"events"`
}
type subParams struct {
	mcp.ParamsBase
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
	Delivery  map[string]any `json:"delivery"`
	Cursor    *string        `json:"cursor"`
}
type subResult struct {
	mcp.ResultBase
	ID            string  `json:"id"`
	RefreshBefore *string `json:"refreshBefore"`
	Cursor        *string `json:"cursor"`
	Truncated     bool    `json:"truncated"`
}
type emptyResult struct{ mcp.ResultBase }

var fails int

func check(ok bool, what string) {
	if ok {
		fmt.Println("PASS", what)
	} else {
		fmt.Println("FAIL", what)
		fails++
	}
}

func main() {
	ctx := context.Background()

	// 1. Raw initialize: is capabilities.events there?
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}}`
	req, _ := http.NewRequest("POST", base+"/mcp", strings.NewReader(init))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	fmt.Println("initialize ->", string(b))
	check(strings.Contains(string(b), `"events":{}`), "initialize advertises capabilities.events")

	// 2. go-sdk client.
	c := mcp.NewClient(&mcp.Implementation{Name: "localtest", Version: "0"}, nil)
	must(mcp.AddSendingCustomMethod[*listParams, *listResult](c, "events/list"))
	must(mcp.AddSendingCustomMethod[*subParams, *subResult](c, "events/subscribe"))
	must(mcp.AddSendingCustomMethod[*subParams, *emptyResult](c, "events/unsubscribe"))
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: base + "/mcp"}, nil)
	must(err)
	defer cs.Close()
	fmt.Println("protocol:", cs.InitializeResult().ProtocolVersion)

	tools, err := cs.ListTools(ctx, nil)
	must(err)
	ro := map[string]bool{}
	for _, t := range tools.Tools {
		ro[t.Name] = t.Annotations != nil && t.Annotations.ReadOnlyHint
		s, _ := json.Marshal(t.InputSchema)
		fmt.Printf("tool %-7s readOnly=%-5v meta=%v schema=%s\n", t.Name, ro[t.Name], t.Meta, s)
	}
	check(len(tools.Tools) == 4, "4 tools")
	check(ro["search"] && ro["read"] && !ro["send"] && !ro["update"], "readOnlyHint only on search/read")
	for _, t := range tools.Tools {
		if t.Name == "send" {
			fp, _ := json.Marshal(t.Meta["openai/fileParams"])
			check(string(fp) == `["attachments"]`, "send has _meta openai/fileParams=[attachments]")
		}
	}

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		must(err)
		return r
	}

	r := call("search", map[string]any{"unread": true})
	fmt.Println("search unread ->", r.Content[0].(*mcp.TextContent).Text)
	check(strings.Contains(r.Content[0].(*mcp.TextContent).Text, `"m3"`) && !strings.Contains(r.Content[0].(*mcp.TextContent).Text, `"m2"`), "search unread=true finds m3, not m2")

	r = call("read", map[string]any{"id": "m3"})
	fmt.Println("read m3 ->", r.Content[0].(*mcp.TextContent).Text)
	r = call("read", map[string]any{"id": "m3", "format": "raw"})
	check(strings.HasPrefix(r.Content[0].(*mcp.TextContent).Text, "From: bob@"), "read raw gives RFC 822")

	r = call("read", map[string]any{"id": "m3", "attachment": 1})
	img, ok := r.Content[1].(*mcp.ImageContent)
	check(ok && img.MIMEType == "image/png", "read attachment 1 is an image block")
	if ok {
		cfg, err := png.DecodeConfig(bytes.NewReader(img.Data))
		check(err == nil, fmt.Sprintf("PNG decodes (%dx%d, %d bytes)", cfg.Width, cfg.Height, len(img.Data)))
		_ = os.WriteFile("/tmp/live-check-attachment1.png", img.Data, 0o644)
	}
	r = call("read", map[string]any{"id": "m3", "attachment": 2})
	er, ok := r.Content[1].(*mcp.EmbeddedResource)
	check(ok && er.Resource.MIMEType == "application/pdf", "read attachment 2 is an embedded resource, application/pdf")
	if ok {
		check(bytes.HasPrefix(er.Resource.Blob, []byte("%PDF-")) && bytes.Contains(er.Resource.Blob, []byte("MARMALADE")), fmt.Sprintf("blob is the raw PDF (%d bytes, uri %s)", len(er.Resource.Blob), er.Resource.URI))
		_ = os.WriteFile("/tmp/live-check-attachment2.pdf", er.Resource.Blob, 0o644)
	}

	// send with a fake ChatGPT file param pointing at a local file server.
	payload := bytes.Repeat([]byte("hello attachment "), 1000)
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write(payload)
	}))
	defer files.Close()
	r = call("send", map[string]any{"to": []string{"x@example.com"}, "subject": "hi", "body": "plain text",
		"attachments": []map[string]any{{"download_url": files.URL + "/f?sig=secret", "file_id": "file_123", "file_name": "notes.txt", "mime_type": "text/plain"}}})
	fmt.Println("send ->", r.Content[0].(*mcp.TextContent).Text)
	sum := sha256.Sum256(payload)
	check(strings.Contains(r.Content[0].(*mcp.TextContent).Text, fmt.Sprintf("%d bytes, sha256 %x", len(payload), sum[:8])), "send downloaded the attachment with right size and hash")

	r = call("update", map[string]any{"ids": []string{"m1"}, "read": true, "flagged": true, "move_to": "Archive"})
	fmt.Println("update ->", r.Content[0].(*mcp.TextContent).Text)
	check(strings.Contains(r.Content[0].(*mcp.TextContent).Text, "mailbox=Archive unread=false flagged=true"), "update changes the fake mail")

	// 3. Events.
	el, err := mcp.CallCustomMethod[*listParams, *listResult](ctx, cs, "events/list", &listParams{})
	must(err)
	j, _ := json.Marshal(el.Events)
	fmt.Println("events/list ->", string(j))
	check(len(el.Events) == 1 && el.Events[0]["name"] == "mail.received", "events/list has mail.received")

	key := make([]byte, 32)
	rand.Read(key)
	secret := "whsec_" + base64.StdEncoding.EncodeToString(key)
	got := make(chan map[string]any, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(r.Header.Get("webhook-id") + "." + r.Header.Get("webhook-timestamp") + "."))
		mac.Write(body)
		valid := r.Header.Get("webhook-signature") == "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil))
		var m map[string]any
		json.Unmarshal(body, &m)
		m["_valid"] = valid
		m["_sub"] = r.Header.Get("X-MCP-Subscription-Id")
		m["_webhook_id"] = r.Header.Get("webhook-id")
		fmt.Printf("webhook receiver got: sigValid=%v headers id=%s sub=%s body=%s\n", valid, m["_webhook_id"], m["_sub"], body)
		if m["type"] == "verification" {
			json.NewEncoder(w).Encode(map[string]any{"challenge": m["challenge"]})
		}
		got <- m
	}))
	defer hook.Close()

	sp := &subParams{Name: "mail.received", Arguments: map[string]any{"mailbox": "INBOX"}, Delivery: map[string]any{"mode": "webhook", "url": hook.URL + "/cb", "secret": secret}}
	sr, err := mcp.CallCustomMethod[*subParams, *subResult](ctx, cs, "events/subscribe", sp)
	must(err)
	fmt.Printf("events/subscribe -> id=%s refreshBefore=%v\n", sr.ID, *sr.RefreshBefore)
	v := <-got
	check(v["type"] == "verification" && v["_valid"] == true, "callback verification was signed and sent")
	sr2, err := mcp.CallCustomMethod[*subParams, *subResult](ctx, cs, "events/subscribe", sp)
	must(err)
	<-got
	check(sr2.ID == sr.ID, "subscribe is idempotent (same id)")

	bad := &subParams{Name: "mail.received", Delivery: map[string]any{"mode": "webhook", "url": hook.URL + "/cb", "secret": "whsec_AAAA"}}
	_, err = mcp.CallCustomMethod[*subParams, *subResult](ctx, cs, "events/subscribe", bad)
	check(err != nil, fmt.Sprintf("short secret rejected (%v)", err))

	tr, err := http.Post(base+"/trigger", "", nil)
	must(err)
	tb, _ := io.ReadAll(tr.Body)
	fmt.Print("trigger -> ", string(tb))
	select {
	case v := <-got:
		d, _ := v["data"].(map[string]any)
		check(v["name"] == "mail.received" && v["_valid"] == true && v["_sub"] == sr.ID && v["_webhook_id"] == v["eventId"] && d["id"] != nil, "mail.received delivered, signed, right headers")
		r = call("read", map[string]any{"id": d["id"]})
		check(strings.Contains(r.Content[0].(*mcp.TextContent).Text, "invoice from November"), "new mail from event is readable")
	case <-time.After(5 * time.Second):
		check(false, "mail.received delivered")
	}

	_, err = mcp.CallCustomMethod[*subParams, *emptyResult](ctx, cs, "events/unsubscribe", &subParams{Name: "mail.received", Arguments: map[string]any{"mailbox": "INBOX"}, Delivery: map[string]any{"mode": "webhook", "url": hook.URL + "/cb"}})
	must(err)
	http.Post(base+"/trigger", "", nil)
	select {
	case <-got:
		check(false, "no delivery after unsubscribe")
	case <-time.After(2 * time.Second):
		check(true, "no delivery after unsubscribe")
	}

	if fails > 0 {
		fmt.Println(fails, "FAILED")
		os.Exit(1)
	}
	fmt.Println("ALL PASS")
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
