// Package events implements MCP Events with webhook delivery, as OpenAI's
// MCP Events docs describe, for one event: mail.received. Subscriptions and
// the last reported mail live in one JSON state file, so both survive a
// restart.
package events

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
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/djosh34/simple-imap-mcp/internal/mail"
)

const (
	// Name is the one event this server sends.
	Name = "mail.received"
	// defaultTTL is how long a subscription lasts when the client asks for
	// no lifetime. ChatGPT refreshes it before then.
	defaultTTL = 30 * 24 * time.Hour
	// verifyFor is how long a verified callback URL needs no new challenge.
	verifyFor = 24 * time.Hour
	// rotateFor is how long the old secret also signs after it changed.
	rotateFor = time.Hour
	// maxField caps from and subject, so an event stays far below OpenAI's
	// 256 KiB limit for one delivery.
	maxField = 1000
)

// Events holds the subscriptions and the last reported mail.
// It is a mail.Watcher.
type Events struct {
	path   string
	client *http.Client
	retry  time.Duration // wait before the second attempt; doubles each time

	mu    sync.Mutex
	state state
}

type state struct {
	// Last is the last mail of INBOX reported, zero before the first start.
	// Its UID is 0 when INBOX was empty at the start.
	Last          last                     `json:"last"`
	Subscriptions map[string]*subscription `json:"subscriptions"`
}

type last struct {
	UIDValidity uint32   `json:"uidvalidity"`
	UID         imap.UID `json:"uid"`
}

func (s *subscription) expired(now time.Time) bool {
	return s.Expires != nil && now.After(*s.Expires)
}

type subscription struct {
	ID      string     `json:"id"`
	URL     string     `json:"url"`
	Secret  string     `json:"secret"`
	Expires *time.Time `json:"expires"` // nil: never
	// Created is when the subscription was made; a refresh keeps it.
	Created time.Time `json:"created"`
	// Verified is when the callback last echoed a challenge.
	Verified time.Time `json:"verified"`
	// OldSecret also signs until OldUntil, after a refresh changed the secret.
	OldSecret string    `json:"old_secret,omitempty"`
	OldUntil  time.Time `json:"old_until,omitzero"`
}

// Load reads the state file at path, or starts empty when it does not exist.
// Webhooks go out through client; use WebhookClient outside tests.
func Load(path string, client *http.Client) (*Events, error) {
	e := &Events{path: path, client: client, retry: time.Second, state: state{Subscriptions: map[string]*subscription{}}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return e, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state file: %w", err)
	}
	if err := json.Unmarshal(b, &e.state); err != nil {
		return nil, fmt.Errorf("state file %s: %w", path, err)
	}
	if e.state.Subscriptions == nil {
		e.state.Subscriptions = map[string]*subscription{}
	}
	return e, nil
}

// saveLocked writes the state to a temp file and renames it over the old
// one, so a crash leaves either the old or the new state.
func (e *Events) saveLocked() error {
	b, err := json.MarshalIndent(e.state, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(e.path), ".state-*")
	if err != nil {
		return fmt.Errorf("state file: %w", err)
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), e.path)
	}
	if err != nil {
		if rerr := os.Remove(tmp.Name()); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			log.Printf("state file: %v", rerr)
		}
		return fmt.Errorf("state file: %w", err)
	}
	return nil
}

// Register adds events/list, events/subscribe and events/unsubscribe to srv.
// The client also needs capabilities.events; see AdvertiseTransport.
func (e *Events) Register(srv *mcp.Server) error {
	return errors.Join(
		mcp.AddReceivingCustomMethod(srv, "events/list", e.list),
		mcp.AddReceivingCustomMethod(srv, "events/subscribe", e.subscribe),
		mcp.AddReceivingCustomMethod(srv, "events/unsubscribe", e.unsubscribe),
	)
}

type object = map[string]any

// Definition is the entry of mail.received in events/list.
type Definition struct {
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Delivery      []string `json:"delivery"`
	InputSchema   object   `json:"inputSchema"`
	PayloadSchema object   `json:"payloadSchema"`
}

var mailReceived = Definition{
	Name:        Name,
	Description: "A new mail arrived in INBOX. Read it with the read tool and its id.",
	Delivery:    []string{"webhook"},
	InputSchema: object{
		"type": "object",
		"properties": object{
			"mailbox": object{"type": "string", "enum": []string{"INBOX"}, "default": "INBOX"},
		},
		"additionalProperties": false,
	},
	PayloadSchema: object{
		"type": "object",
		"properties": object{
			"id":      object{"type": "string", "description": "Mail id for the read and update tools."},
			"from":    object{"type": "string"},
			"subject": object{"type": "string"},
			"date":    object{"type": "string", "format": "date-time"},
		},
		"required":             []string{"id", "from", "subject", "date"},
		"additionalProperties": false,
	},
}

type ListParams struct {
	mcp.ParamsBase
}

type ListResult struct {
	mcp.ResultBase
	Events []Definition `json:"events"`
}

func (e *Events) list(context.Context, *mcp.ServerSession, *ListParams) (*ListResult, error) {
	return &ListResult{Events: []Definition{mailReceived}}, nil
}

type Delivery struct {
	Mode   string `json:"mode"`
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}

type SubscribeParams struct {
	mcp.ParamsBase
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Delivery  Delivery        `json:"delivery"`
	// TTLMs is the lifetime in milliseconds the client asks for: absent for
	// the server default, null for no expiry.
	TTLMs json.RawMessage `json:"ttlMs,omitempty"`
}

type SubscribeResult struct {
	mcp.ResultBase
	ID            string  `json:"id"`
	RefreshBefore *string `json:"refreshBefore"`
	Cursor        *string `json:"cursor"`
	Truncated     bool    `json:"truncated"`
}

type EmptyResult struct{ mcp.ResultBase }

func rpcError(code int64, msg, reason string) error {
	data, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		return err
	}
	return &jsonrpc.Error{Code: code, Message: msg, Data: data}
}

// callbackError is CallbackEndpointError from OpenAI's docs.
const callbackError = -32015

// check accepts the same INBOX watch with or without an explicit mailbox.
func check(name string, args json.RawMessage) error {
	if name != Name {
		return rpcError(jsonrpc.CodeInvalidParams, "unknown event "+strconv.Quote(name), "unknown_event")
	}
	if a := strings.TrimSpace(string(args)); a != "" && a != "null" {
		var m map[string]string
		if err := json.Unmarshal(args, &m); err != nil || len(m) > 1 || (len(m) == 1 && m["mailbox"] != "INBOX") {
			return rpcError(jsonrpc.CodeInvalidParams, Name+` accepts only {} or {"mailbox":"INBOX"}`, "invalid_arguments")
		}
	}
	return nil
}

// subscriptionID is the same for the same callback URL, so a refresh
// updates the subscription instead of adding one. Both argument forms
// select INBOX, so the mailbox does not change the subscription ID.
func subscriptionID(callback string) string {
	h := sha256.Sum256([]byte(Name + "\x00" + callback))
	return "sub_" + hex.EncodeToString(h[:12])
}

func (e *Events) subscribe(ctx context.Context, _ *mcp.ServerSession, p *SubscribeParams) (*SubscribeResult, error) {
	if err := check(p.Name, p.Arguments); err != nil {
		return nil, err
	}
	if p.Delivery.Mode != "webhook" {
		return nil, rpcError(jsonrpc.CodeInvalidParams, "only webhook delivery is supported", "unsupported_delivery")
	}
	if key, err := secretKey(p.Delivery.Secret); err != nil || len(key) < 24 || len(key) > 64 {
		return nil, rpcError(jsonrpc.CodeInvalidParams, "secret must be whsec_ and the base64 of 24 to 64 bytes", "invalid_secret")
	}
	if err := checkURL(p.Delivery.URL); err != nil {
		return nil, rpcError(jsonrpc.CodeInvalidParams, err.Error(), "invalid_url")
	}
	ttl, err := lifetime(p.TTLMs)
	if err != nil {
		return nil, rpcError(jsonrpc.CodeInvalidParams, err.Error(), "invalid_ttl")
	}
	now := time.Now().UTC()
	sub := &subscription{ID: subscriptionID(p.Delivery.URL), URL: p.Delivery.URL, Secret: p.Delivery.Secret, Verified: now}
	e.mu.Lock()
	prev := e.state.Subscriptions[sub.ID]
	e.mu.Unlock()
	if prev != nil && now.Sub(prev.Verified) < verifyFor {
		sub.Verified = prev.Verified // a refresh of a recently verified URL
	} else if err := e.verify(ctx, sub); err != nil {
		reason := "challenge_failed"
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "timeout"
		}
		return nil, rpcError(callbackError, "callback verification failed: "+err.Error(), reason)
	}
	res := &SubscribeResult{ID: sub.ID}
	if ttl > 0 {
		exp := time.Now().UTC().Add(ttl)
		sub.Expires = &exp
		s := exp.Format(time.RFC3339)
		res.RefreshBefore = &s
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// The subscription this one replaces, read again under the lock, in case
	// another subscribe for the same URL ran during the verification.
	old, had := e.state.Subscriptions[sub.ID]
	sub.Created = now
	// A refresh, unless the old one has expired by now, also during the
	// verification above; then this is a new subscription.
	if had && !old.expired(time.Now()) {
		sub.Created = old.Created
		sub.OldSecret, sub.OldUntil = old.OldSecret, old.OldUntil
		if old.Secret != sub.Secret {
			sub.OldSecret, sub.OldUntil = old.Secret, now.Add(rotateFor)
		}
	}
	e.state.Subscriptions[sub.ID] = sub
	if err := e.saveLocked(); err != nil {
		if had {
			e.state.Subscriptions[sub.ID] = old
		} else {
			delete(e.state.Subscriptions, sub.ID)
		}
		return nil, err
	}
	log.Printf("events: subscribed %s, expires %s", sub.ID, orNever(res.RefreshBefore))
	return res, nil
}

// lifetime reads ttlMs: absent is the default, null is no expiry (0).
// A shorter lifetime than asked for is never granted.
func lifetime(raw json.RawMessage) (time.Duration, error) {
	switch s := strings.TrimSpace(string(raw)); s {
	case "":
		return defaultTTL, nil
	case "null":
		return 0, nil
	default:
		ms, err := strconv.ParseInt(s, 10, 64)
		if err != nil || ms <= 0 {
			return 0, fmt.Errorf("ttlMs must be a positive integer or null, not %s", s)
		}
		return time.Duration(ms) * time.Millisecond, nil
	}
}

func orNever(s *string) string {
	if s == nil {
		return "never"
	}
	return *s
}

func (e *Events) unsubscribe(_ context.Context, _ *mcp.ServerSession, p *SubscribeParams) (*EmptyResult, error) {
	if err := check(p.Name, p.Arguments); err != nil {
		return nil, err
	}
	id := subscriptionID(p.Delivery.URL)
	e.mu.Lock()
	defer e.mu.Unlock()
	old, ok := e.state.Subscriptions[id]
	if !ok {
		return &EmptyResult{}, nil
	}
	delete(e.state.Subscriptions, id)
	if err := e.saveLocked(); err != nil {
		e.state.Subscriptions[id] = old
		return nil, err
	}
	log.Printf("events: unsubscribed %s", id)
	return &EmptyResult{}, nil
}

// verify sends a fresh challenge to the callback, which must echo it.
func (e *Events) verify(ctx context.Context, sub *subscription) error {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	challenge := base64.RawURLEncoding.EncodeToString(b)
	body, err := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	if err != nil {
		return err
	}
	status, resp, err := e.post(ctx, sub, "msg_verification_"+hex.EncodeToString(b[:8]), body)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("HTTP %d", status)
	}
	var echo struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(resp, &echo); err != nil || subtle.ConstantTimeCompare([]byte(echo.Challenge), []byte(challenge)) != 1 {
		return errors.New("the callback did not echo the challenge")
	}
	return nil
}

// Last implements mail.Watcher.
func (e *Events) Last() mail.ID {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state.Last.UIDValidity == 0 {
		return mail.ID{}
	}
	return mail.ID{Mailbox: "INBOX", UIDValidity: e.state.Last.UIDValidity, UID: e.state.Last.UID}
}

// Start implements mail.Watcher.
func (e *Events) Start(id mail.ID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state.Last = last{id.UIDValidity, id.UID}
	return e.saveLocked()
}

// envelope is the body of one delivery.
type envelope struct {
	EventID   string  `json:"eventId"`
	Name      string  `json:"name"`
	Timestamp string  `json:"timestamp"`
	Data      payload `json:"data"`
	Cursor    *string `json:"cursor"`
}

type payload struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	Subject string `json:"subject"`
	Date    string `json:"date"`
}

// EventID is the event id of a mail. It comes from the full mail id, with
// UIDVALIDITY, so a retry or a second report of the same mail after a crash
// keeps it, and a new mail never reuses it.
func EventID(id mail.ID) string {
	return fmt.Sprintf("evt_%d_%d", id.UIDValidity, id.UID)
}

// Report implements mail.Watcher: it sends mail.received to every
// subscription, then saves m as the last reported mail. A delivery that
// still fails after its retries, about two minutes, is logged and dropped,
// so one dead callback does not stop push for the others.
func (e *Events) Report(ctx context.Context, m mail.NewMail) error {
	body, err := json.Marshal(envelope{
		EventID:   EventID(m.ID),
		Name:      Name,
		Timestamp: m.Received.Format(time.RFC3339),
		Data:      payload{ID: m.ID.String(), From: clip(m.From), Subject: clip(m.Subject), Date: m.Date.Format(time.RFC3339)},
	})
	if err != nil {
		return err
	}

	// Each subscription with its creation time, so a newer subscription at
	// the same URL does not get this mail.
	e.mu.Lock()
	created := map[string]time.Time{}
	for id, s := range e.state.Subscriptions {
		created[id] = s.Created
	}
	e.mu.Unlock()

	// All subscriptions at once, so a failing one does not delay this mail for
	// the others. Later mail still waits until every delivery of this one ends.
	var wg sync.WaitGroup
	for _, id := range slices.Sorted(maps.Keys(created)) {
		wg.Go(func() { e.deliver(ctx, id, created[id], EventID(m.ID), body) })
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err // not saved, so the mail is reported again after a restart
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.state.Last = last{m.ID.UIDValidity, m.ID.UID}
	return e.saveLocked()
}

// clip cuts s to at most maxField bytes, without splitting a character.
func clip(s string) string {
	if len(s) <= maxField {
		return s
	}
	start := maxField // start of the character that holds byte maxField
	for start > 0 && !utf8.RuneStart(s[start]) {
		start--
	}
	// A size above 1 is a valid character; an invalid byte decodes to size 1.
	if _, size := utf8.DecodeRuneInString(s[start:]); size > 1 && start+size > maxField {
		return s[:start] // a valid character crosses the cut
	}
	return s[:maxField]
}

// current returns the subscription stored as id, or nil when it was
// removed, has expired, or id now names a newer subscription with another
// creation time. It removes an expired subscription.
func (e *Events) current(id string, created time.Time) *subscription {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.state.Subscriptions[id]
	if s == nil || !s.Created.Equal(created) {
		return nil
	}
	if s.expired(time.Now()) {
		log.Printf("events: %s expired", id)
		delete(e.state.Subscriptions, id)
		return nil
	}
	return s
}

// deliver posts one event to subscription id, with up to 8 attempts spread
// over about two minutes plus request time, so a short outage of the
// callback loses nothing.
// Only network errors, 5xx, 408 and 429 are retried.
// Each attempt uses the subscription as stored then: an unsubscribe stops
// the retries, and a refresh, which keeps the id, makes them use the new
// secret. A 410 Gone ends the subscription; Report saves that.
func (e *Events) deliver(ctx context.Context, id string, created time.Time, eventID string, body []byte) {
	wait := e.retry
	for attempt := 1; ; attempt++ {
		s := e.current(id, created)
		if s == nil {
			return
		}
		status, _, err := e.post(ctx, s, eventID, body)
		switch {
		case err == nil && status >= 200 && status <= 299:
			log.Printf("events: %s delivered to %s", eventID, s.ID)
			return
		case status == http.StatusGone:
			log.Printf("events: %s answered 410, removing it", s.ID)
			e.mu.Lock()
			if e.state.Subscriptions[s.ID] == s {
				delete(e.state.Subscriptions, s.ID)
			}
			e.mu.Unlock()
			return
		case status >= 300 && status <= 499 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
			// A redirect, 413 and other client errors will not change on a retry.
			log.Printf("events: %s answered %d for %s, not retrying", s.ID, status, eventID)
			return
		case err == nil:
			err = fmt.Errorf("HTTP %d", status)
		}
		if attempt == 8 || ctx.Err() != nil {
			log.Printf("events: %s to %s failed after %d attempts: %v", eventID, s.ID, attempt, err)
			return
		}
		log.Printf("events: %s to %s attempt %d: %v; retrying in %s", eventID, s.ID, attempt, err, wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait *= 2
	}
}

// post sends a signed webhook request and returns the status and up to
// 64 KiB of the response.
func (e *Events) post(ctx context.Context, s *subscription, webhookID string, body []byte) (int, []byte, error) {
	if err := checkURL(s.URL); err != nil {
		return 0, nil, err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	secrets := []string{s.Secret}
	if s.OldSecret != "" && time.Now().Before(s.OldUntil) {
		secrets = append(secrets, s.OldSecret)
	}
	var sigs []string
	for _, secret := range secrets {
		sig, err := sign(secret, webhookID, ts, body)
		if err != nil {
			return 0, nil, err
		}
		sigs = append(sigs, sig)
	}
	sig := strings.Join(sigs, " ")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", webhookID)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", sig)
	req.Header.Set("X-MCP-Subscription-Id", s.ID)
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		return resp.StatusCode, nil, errors.New("the callback redirects, which is not allowed")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, b, err
}

// checkURL allows only https URLs without user info or fragment.
func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("callback url must be https, with a host and without user info or fragment")
	}
	return nil
}

func secretKey(secret string) ([]byte, error) {
	rest, ok := strings.CutPrefix(secret, "whsec_")
	if !ok {
		return nil, errors.New("secret does not start with whsec_")
	}
	return base64.StdEncoding.Strict().DecodeString(rest)
}

// sign is the Standard Webhooks signature: v1, then the base64 of
// HMAC-SHA256 over "<id>.<timestamp>.<body>".
func sign(secret, id, ts string, body []byte) (string, error) {
	key, err := secretKey(secret)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}
