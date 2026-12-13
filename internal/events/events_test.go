package events

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/djosh34/simple-imap-mcp/internal/mail"
)

var secret = "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32))

// hook is a webhook endpoint. It echoes challenges and answers events with
// the next status from statuses, then 200.
type hook struct {
	srv *httptest.Server

	mu            sync.Mutex
	statuses      []int
	ids           []string // webhook-id of every event request
	sigs          []string // webhook-signature of every event request
	verifications int
	// hold, when set, delays the answer to the first event request until
	// it is closed.
	hold chan struct{}
}

func newHook(t *testing.T, statuses ...int) *hook {
	h := &hook{statuses: statuses}
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v struct{ Type, Challenge string }
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			t.Error(err)
		}
		h.mu.Lock()
		if v.Type == "verification" {
			h.verifications++
			h.mu.Unlock()
			if err := json.NewEncoder(w).Encode(map[string]string{"challenge": v.Challenge}); err != nil {
				t.Error(err)
			}
			return
		}
		h.ids = append(h.ids, r.Header.Get("webhook-id"))
		h.sigs = append(h.sigs, r.Header.Get("webhook-signature"))
		status := http.StatusOK
		if len(h.statuses) > 0 {
			status = h.statuses[0]
			h.statuses = h.statuses[1:]
		}
		hold := h.hold
		if len(h.ids) == 1 && hold != nil {
			h.mu.Unlock()
			<-hold
		} else {
			h.mu.Unlock()
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hook) got() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.ids...)
}

func load(t *testing.T, path string, client *http.Client) *Events {
	t.Helper()
	e, err := Load(path, client)
	if err != nil {
		t.Fatal(err)
	}
	e.retry = time.Millisecond
	return e
}

func params(url string) *SubscribeParams {
	return &SubscribeParams{Name: Name, Delivery: Delivery{Mode: "webhook", URL: url, Secret: secret}}
}

var newMail = mail.NewMail{ID: mail.ID{Mailbox: "INBOX", UIDValidity: 7, UID: 42}, From: "a@example.com", Subject: "Hi", Date: time.Now()}

func TestSubscribeAndDeliver(t *testing.T) {
	ctx := context.Background()
	h := newHook(t, http.StatusInternalServerError, http.StatusBadGateway)
	path := filepath.Join(t.TempDir(), "state.json")
	e := load(t, path, h.srv.Client())

	res, err := e.subscribe(ctx, nil, params(h.srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if res.RefreshBefore == nil || res.Cursor != nil {
		t.Errorf("result = %+v", res)
	}
	// Subscribing again with the same URL updates the subscription.
	again, err := e.subscribe(ctx, nil, params(h.srv.URL))
	if err != nil || again.ID != res.ID || len(e.state.Subscriptions) != 1 {
		t.Fatalf("second subscribe: %+v %v, %d subscriptions", again, err, len(e.state.Subscriptions))
	}

	// Two failures, then success: three attempts with the same event id.
	if err := e.Report(ctx, newMail); err != nil {
		t.Fatal(err)
	}
	if got := h.got(); len(got) != 3 || got[0] != "evt_7_42" || got[2] != got[0] {
		t.Errorf("webhook ids = %v", got)
	}

	// The state survives a restart.
	e = load(t, path, h.srv.Client())
	if e.Last() != newMail.ID || len(e.state.Subscriptions) != 1 {
		t.Errorf("after reload: last %s, %d subscriptions", e.Last(), len(e.state.Subscriptions))
	}

	// Unsubscribe stops delivery.
	if _, err := e.unsubscribe(ctx, nil, &SubscribeParams{Name: Name, Delivery: Delivery{Mode: "webhook", URL: h.srv.URL}}); err != nil {
		t.Fatal(err)
	}
	next := newMail
	next.ID.UID++
	if err := e.Report(ctx, next); err != nil {
		t.Fatal(err)
	}
	if got := h.got(); len(got) != 3 {
		t.Errorf("delivered after unsubscribe: %v", got)
	}
}

func TestInboxSubscriptionArguments(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ create, refresh string }{
		{`{}`, `{"mailbox":"INBOX"}`},
		{`{"mailbox":"INBOX"}`, `{}`},
	} {
		t.Run(tc.create, func(t *testing.T) {
			h := newHook(t)
			path := filepath.Join(t.TempDir(), "state.json")
			e := load(t, path, h.srv.Client())
			p := params(h.srv.URL)
			p.Arguments = json.RawMessage(tc.create)
			first, err := e.subscribe(ctx, nil, p)
			if err != nil {
				t.Fatal(err)
			}

			e = load(t, path, h.srv.Client())
			p.Arguments = json.RawMessage(tc.refresh)
			again, err := e.subscribe(ctx, nil, p)
			if err != nil {
				t.Fatal(err)
			}
			if again.ID != first.ID || len(e.state.Subscriptions) != 1 {
				t.Fatal("refresh did not reuse the saved INBOX subscription")
			}
			if _, err := e.unsubscribe(ctx, nil, p); err != nil {
				t.Fatal(err)
			}
			if len(e.state.Subscriptions) != 0 {
				t.Fatal("INBOX subscription still active after unsubscribe")
			}
		})
	}
}

func TestGoneEndsSubscription(t *testing.T) {
	h := newHook(t, http.StatusGone)
	e := load(t, filepath.Join(t.TempDir(), "state.json"), h.srv.Client())
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err != nil {
		t.Fatal(err)
	}
	if err := e.Report(context.Background(), newMail); err != nil {
		t.Fatal(err)
	}
	if len(h.got()) != 1 || len(e.state.Subscriptions) != 0 {
		t.Errorf("after 410: %d attempts, %d subscriptions", len(h.got()), len(e.state.Subscriptions))
	}
}

func TestSubscribeRejects(t *testing.T) {
	h := newHook(t)
	e := load(t, filepath.Join(t.TempDir(), "state.json"), h.srv.Client())
	bad := map[string]func(p *SubscribeParams){
		"event":   func(p *SubscribeParams) { p.Name = "mail.sent" },
		"mailbox": func(p *SubscribeParams) { p.Arguments = json.RawMessage(`{"mailbox":"Sent"}`) },
		"extra":   func(p *SubscribeParams) { p.Arguments = json.RawMessage(`{"mailbox":"INBOX","other":"x"}`) },
		"null":    func(p *SubscribeParams) { p.Arguments = json.RawMessage(`{"mailbox":null}`) },
		"mode":    func(p *SubscribeParams) { p.Delivery.Mode = "poll" },
		"secret":  func(p *SubscribeParams) { p.Delivery.Secret = "whsec_c2hvcnQ=" },
		"http":    func(p *SubscribeParams) { p.Delivery.URL = strings.Replace(p.Delivery.URL, "https", "http", 1) },
		"ttl":     func(p *SubscribeParams) { p.TTLMs = json.RawMessage(`-5`) },
	}
	for name, change := range bad {
		p := params(h.srv.URL)
		change(p)
		var rpcErr *jsonrpc.Error
		if _, err := e.subscribe(context.Background(), nil, p); !errors.As(err, &rpcErr) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// A callback that does not echo the challenge.
	silent := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer silent.Close()
	e.client = silent.Client()
	if _, err := e.subscribe(context.Background(), nil, params(silent.URL)); err == nil || !strings.Contains(err.Error(), "did not echo") {
		t.Errorf("no echo: err = %v", err)
	}
	e.client = h.srv.Client()
	if len(e.state.Subscriptions) != 0 {
		t.Errorf("%d subscriptions stored", len(e.state.Subscriptions))
	}
	// An empty arguments object is fine.
	p := params(h.srv.URL)
	p.Arguments = json.RawMessage(`{}`)
	if _, err := e.subscribe(context.Background(), nil, p); err != nil {
		t.Error(err)
	}
}

// The production client refuses a callback on a local address, such as the
// test hook.
func TestWebhookClientRefusesLocal(t *testing.T) {
	h := newHook(t)
	e := load(t, filepath.Join(t.TempDir(), "state.json"), WebhookClient())
	_, err := e.subscribe(context.Background(), nil, params(h.srv.URL))
	if err == nil || !strings.Contains(err.Error(), "is not public") {
		t.Errorf("err = %v", err)
	}
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "192.168.1.1": false, "100.64.0.1": false,
		"169.254.1.1": false, "::1": false, "fd00::1": false, "::ffff:127.0.0.1": false, "198.51.100.7": false,
	} {
		if got := publicAddress(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddress(%s) = %v", addr, got)
		}
	}
}

func TestAdvertise(t *testing.T) {
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "s", Version: "0"}, nil)
	serverT, clientT := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = srv.Run(ctx, AdvertiseTransport{Transport: serverT}) }() // ends with ctx
	conn, err := clientT.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, err := jsonrpc.MakeID(float64(1))
	if err != nil {
		t.Fatal(err)
	}
	init := json.RawMessage(`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"0"}}`)
	if err := conn.Write(ctx, &jsonrpc.Request{ID: id, Method: "initialize", Params: init}); err != nil {
		t.Fatal(err)
	}
	msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(msg.(*jsonrpc.Response).Result, &res); err != nil {
		t.Fatal(err)
	}
	if string(res.Capabilities["events"]) != "{}" {
		t.Errorf("capabilities = %v", res.Capabilities)
	}
}

// Unsubscribing while a delivery is being retried stops the retries.
func TestUnsubscribeStopsRetries(t *testing.T) {
	h := newHook(t, 500, 500, 500, 500, 500, 500, 500, 500)
	e := load(t, filepath.Join(t.TempDir(), "state.json"), h.srv.Client())
	e.retry = 100 * time.Millisecond
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.Report(context.Background(), newMail) }()
	for len(h.got()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := e.unsubscribe(context.Background(), nil, &SubscribeParams{Name: Name, Delivery: Delivery{Mode: "webhook", URL: h.srv.URL}}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := len(h.got()); n > 2 {
		t.Errorf("%d attempts after unsubscribe", n)
	}
}

// A huge subject is cut, so the event still goes out.
func TestLongSubject(t *testing.T) {
	h := newHook(t)
	e := load(t, filepath.Join(t.TempDir(), "state.json"), h.srv.Client())
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err != nil {
		t.Fatal(err)
	}
	m := newMail
	m.Subject = strings.Repeat("é", 300<<10)
	if err := e.Report(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if len(h.got()) != 1 {
		t.Errorf("delivered %d times", len(h.got()))
	}
	if got := clip(m.Subject); len(got) > maxField || !utf8.ValidString(got) {
		t.Errorf("clip gave %d bytes", len(got))
	}
}

// When the state file cannot be written, subscribe changes nothing.
func TestSubscribeSaveFails(t *testing.T) {
	h := newHook(t)
	e := load(t, filepath.Join(t.TempDir(), "missing-dir", "state.json"), h.srv.Client())
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err == nil {
		t.Fatal("no error")
	}
	if len(e.state.Subscriptions) != 0 {
		t.Errorf("%d subscriptions after a failed save", len(e.state.Subscriptions))
	}
}

// A refresh while a delivery is being retried keeps the retries going, so
// the event still arrives.
func TestRefreshKeepsRetries(t *testing.T) {
	h := newHook(t, 500, 500)
	e := load(t, filepath.Join(t.TempDir(), "state.json"), h.srv.Client())
	e.retry = 100 * time.Millisecond
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.Report(context.Background(), newMail) }()
	for len(h.got()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := h.got(); len(got) != 3 {
		t.Errorf("%d attempts, want 3 (two failures, then success)", len(got))
	}
}

// A client error other than 408 and 429 is not retried, and a failing
// subscription does not hold up a working one.
func TestNoRetryOnClientError(t *testing.T) {
	bad := newHook(t, 404, 404, 404)
	good := newHook(t)
	path := filepath.Join(t.TempDir(), "state.json")
	e := load(t, path, bad.srv.Client())
	if _, err := e.subscribe(context.Background(), nil, params(bad.srv.URL)); err != nil {
		t.Fatal(err)
	}
	e.client = good.srv.Client()
	if _, err := e.subscribe(context.Background(), nil, params(good.srv.URL)); err != nil {
		t.Fatal(err)
	}
	// Both test servers use the same test CA, so one client serves both.
	if err := e.Report(context.Background(), newMail); err != nil {
		t.Fatal(err)
	}
	if len(bad.got()) != 1 || len(good.got()) != 1 {
		t.Errorf("attempts: failing %d, working %d; want 1 each", len(bad.got()), len(good.got()))
	}
}

func TestClipInvalidUTF8(t *testing.T) {
	s := "a\xff" + strings.Repeat("b", 2000)
	if got := clip(s); len(got) != maxField || got[:2] != "a\xff" {
		t.Errorf("clip kept %d bytes", len(got))
	}
}

// A refresh within a day needs no new challenge, and after a new secret
// both secrets sign for a while.
func TestRefreshNewSecret(t *testing.T) {
	h := newHook(t)
	e := load(t, filepath.Join(t.TempDir(), "state.json"), h.srv.Client())
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err != nil {
		t.Fatal(err)
	}
	p := params(h.srv.URL)
	p.Delivery.Secret = "whsec_" + base64.StdEncoding.EncodeToString([]byte("another secret of 32 bytes!!!!!"))
	if _, err := e.subscribe(context.Background(), nil, p); err != nil {
		t.Fatal(err)
	}
	if err := e.Report(context.Background(), newMail); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.verifications != 1 {
		t.Errorf("%d verifications, want 1", h.verifications)
	}
	if len(h.sigs) != 1 || len(strings.Fields(h.sigs[0])) != 2 {
		t.Errorf("signatures = %q, want two", h.sigs)
	}
}

// A new subscription at the same URL, made after an unsubscribe during
// retries, does not get the old mail.
func TestResubscribeStopsOldRetries(t *testing.T) {
	h := newHook(t, 500, 500, 500, 500, 500, 500, 500, 500)
	h.hold = make(chan struct{})
	release := sync.OnceFunc(func() { close(h.hold) })
	t.Cleanup(release) // runs before the hook closes, also when the test stops early
	e := load(t, filepath.Join(t.TempDir(), "state.json"), h.srv.Client())
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.Report(context.Background(), newMail) }()
	for len(h.got()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	// The first attempt waits for its answer while the subscription is
	// replaced.
	if _, err := e.unsubscribe(context.Background(), nil, &SubscribeParams{Name: Name, Delivery: Delivery{Mode: "webhook", URL: h.srv.URL}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.subscribe(context.Background(), nil, params(h.srv.URL)); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := len(h.got()); n != 1 {
		t.Errorf("%d attempts, want 1: the new subscription got the old mail", n)
	}
}

func TestClipBoundary(t *testing.T) {
	ascii := strings.Repeat("a", maxField)
	if got := clip(ascii + "\x80rest"); got != ascii {
		t.Errorf("stray byte after the cut: kept %d bytes", len(got))
	}
	if got := clip(strings.Repeat("a", maxField-1) + "é" + "rest"); got != strings.Repeat("a", maxField-1) {
		t.Errorf("character across the cut: kept %d bytes", len(got))
	}
	if got := clip(strings.Repeat("a", maxField-2) + "\uFFFD" + "rest"); got != strings.Repeat("a", maxField-2) {
		t.Errorf("U+FFFD across the cut: kept %d bytes", len(got))
	}
}
