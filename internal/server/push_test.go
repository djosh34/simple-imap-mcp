package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/djosh34/simple-imap-mcp/internal/config"
	"github.com/djosh34/simple-imap-mcp/internal/events"
	"github.com/djosh34/simple-imap-mcp/internal/mail"
	"github.com/djosh34/simple-imap-mcp/internal/testmail"
)

// secret is a webhook secret: whsec_ and the base64 of 32 bytes.
var secret = "whsec_" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

type delivery struct {
	webhookID      string
	subscriptionID string
	EventID        string `json:"eventId"`
	Name           string `json:"name"`
	Timestamp      string `json:"timestamp"`
	Data           struct {
		ID      string `json:"id"`
		From    string `json:"from"`
		Subject string `json:"subject"`
		Date    string `json:"date"`
	} `json:"data"`
}

// receiver is a webhook endpoint over TLS, like ChatGPT's. It checks the
// signature of every request and echoes verification challenges.
type receiver struct {
	srv        *httptest.Server
	deliveries chan delivery
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{deliveries: make(chan delivery, 100)}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		key, err := base64.StdEncoding.DecodeString(secret[len("whsec_"):])
		if err != nil {
			t.Error(err)
			return
		}
		mac := hmac.New(sha256.New, key)
		fmt.Fprintf(mac, "%s.%s.%s", req.Header.Get("webhook-id"), req.Header.Get("webhook-timestamp"), body)
		if want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)); req.Header.Get("webhook-signature") != want {
			t.Errorf("bad signature %q", req.Header.Get("webhook-signature"))
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		var v struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
		}
		if err := json.Unmarshal(body, &v); err != nil {
			t.Error(err)
			return
		}
		if v.Type == "verification" {
			if err := json.NewEncoder(w).Encode(map[string]string{"challenge": v.Challenge}); err != nil {
				t.Error(err)
			}
			return
		}
		var d delivery
		if err := json.Unmarshal(body, &d); err != nil {
			t.Error(err)
			return
		}
		d.webhookID = req.Header.Get("webhook-id")
		d.subscriptionID = req.Header.Get("X-MCP-Subscription-Id")
		r.deliveries <- d
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// next waits for the next delivery.
func (r *receiver) next(t *testing.T) delivery {
	t.Helper()
	select {
	case d := <-r.deliveries:
		return d
	case <-time.After(20 * time.Second):
		t.Fatal("no webhook arrived")
		return delivery{}
	}
}

// none checks that no delivery arrives for a while.
func (r *receiver) none(t *testing.T) {
	t.Helper()
	select {
	case d := <-r.deliveries:
		t.Errorf("unexpected webhook %s for %q", d.EventID, d.Data.Subject)
	case <-time.After(2 * time.Second):
	}
}

// pushServer is one run of the server with events: the MCP server as the
// tunnel serves it, and the INBOX watcher.
type pushServer struct {
	ev   *events.Events
	cs   *mcp.ClientSession
	stop func()
}

// startPush starts the server with the state file at statePath. On the first
// start it waits until the watcher has read INBOX.
func startPush(t *testing.T, cfg *config.Config, statePath string, client *http.Client) *pushServer {
	t.Helper()
	ev, err := events.Load(statePath, client)
	if err != nil {
		t.Fatal(err)
	}
	account, err := mail.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(account, ev, cfg.MaxAttachmentBytes).MCP(true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serverT, clientT := mcp.NewInMemoryTransports()
	go func() { _ = srv.Run(ctx, events.AdvertiseTransport{Transport: serverT}) }() // ends with ctx
	watched := make(chan error, 1)
	go func() { watched <- account.Watch(ctx, ev) }()

	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	for _, m := range []string{"events/subscribe", "events/unsubscribe"} {
		if err := mcp.AddSendingCustomMethod[*events.SubscribeParams, *events.SubscribeResult](c, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := mcp.AddSendingCustomMethod[*events.ListParams, *events.ListResult](c, "events/list"); err != nil {
		t.Fatal(err)
	}
	cs, err := c.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; ev.Last().UIDValidity == 0; i++ {
		if i == 100 {
			t.Fatal("the watcher did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	stopped := false
	p := &pushServer{ev: ev, cs: cs, stop: func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-watched; err != nil {
			t.Errorf("watch: %v", err)
		}
		_ = cs.Close()
	}}
	t.Cleanup(p.stop)
	return p
}

func (p *pushServer) subscribe(t *testing.T, url string) string {
	t.Helper()
	res, err := mcp.CallCustomMethod[*events.SubscribeParams, *events.SubscribeResult](context.Background(), p.cs, "events/subscribe", &events.SubscribeParams{
		Name:     events.Name,
		Delivery: events.Delivery{Mode: "webhook", URL: url, Secret: secret},
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	return res.ID
}

// testPush checks that each mail sent over SMTP gives exactly one signed
// mail.received webhook, also across restarts.
func testPush(t *testing.T, cfg *config.Config) {
	r := newReceiver(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	tools := connect(t, cfg) // sends mail while the push server is down
	me := cfg.SMTP.FromAddress

	// Mail from before the first start is not reported.
	ok(t, tools, "send", map[string]any{"to": []string{me}, "subject": "Push old", "body": "Old."})
	waitFor(t, tools, "INBOX", "Push old")

	p := startPush(t, cfg, statePath, r.srv.Client())
	subID := p.subscribe(t, r.srv.URL+"/hook")

	ok(t, tools, "send", map[string]any{"to": []string{me}, "subject": "Push one", "body": "One."})
	d := r.next(t)
	id := waitFor(t, tools, "INBOX", "Push one").Mails[0].ID
	mailID, err := mail.ParseID(id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != events.Name || d.Data.ID != id || d.Data.Subject != "Push one" || d.Data.From != cfg.SMTP.FromName+" <"+me+">" ||
		d.EventID != events.EventID(mailID) || d.webhookID != d.EventID || d.subscriptionID != subID {
		t.Errorf("delivery = %+v", d)
	}
	if _, err := time.Parse(time.RFC3339, d.Data.Date); err != nil {
		t.Errorf("date: %v", err)
	}
	r.none(t)

	// Restart with no new mail: nothing is sent again.
	p.stop()
	p = startPush(t, cfg, statePath, r.srv.Client())
	r.none(t)

	// Mail that arrives while the server is down is reported after the restart.
	p.stop()
	ok(t, tools, "send", map[string]any{"to": []string{me}, "subject": "Push two", "body": "Two."})
	waitFor(t, tools, "INBOX", "Push two")
	startPush(t, cfg, statePath, r.srv.Client())
	if d := r.next(t); d.Data.Subject != "Push two" {
		t.Errorf("after restart got %q, want Push two", d.Data.Subject)
	}
	r.none(t)
}

func TestPush(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	testPush(t, env.Config(t))
}

// A new UIDVALIDITY makes the saved last mail meaningless: the watcher
// starts at the end of INBOX again.
func TestPushNewUIDValidity(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	cfg := env.Config(t)
	env.Append(t, "INBOX", []byte(plainMail))
	tools := connect(t, cfg)
	old, err := mail.ParseID(search(t, tools, nil).Mails[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	stale := fmt.Sprintf(`{"last": {"uidvalidity": %d, "uid": 0}}`, old.UIDValidity+1)
	if err := os.WriteFile(statePath, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newReceiver(t)
	p := startPush(t, cfg, statePath, r.srv.Client())
	for i := 0; p.ev.Last().UIDValidity != old.UIDValidity; i++ {
		if i == 100 {
			t.Fatalf("last = %s, want the UIDVALIDITY of INBOX", p.ev.Last())
		}
		time.Sleep(100 * time.Millisecond)
	}
	p.subscribe(t, r.srv.URL)
	r.none(t)
	ok(t, tools, "send", map[string]any{"to": []string{cfg.SMTP.FromAddress}, "subject": "After reset", "body": "New."})
	if d := r.next(t); d.Data.Subject != "After reset" {
		t.Errorf("got %q", d.Data.Subject)
	}
}
