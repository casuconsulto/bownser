// package apiclient is the hardchats api client: POST /ingest,
// GET /outbox, POST /ack. ported from bouncer/http_client.py.
//
// one keep-alive connection pool per client instance: callers that
// must not queue behind each other (outbox polling vs ingest/ack)
// use separate instances, hence separate transports. a dead
// connection is dropped and rebuilt by the transport; GETs retry
// once on transport error, POSTs never auto-retry (the server may
// already have them).
package apiclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/ozmos343/bownser/go/internal/channelstate"
	"github.com/ozmos343/bownser/go/internal/irc"
)

type Options struct {
	Timeout   time.Duration // default 8s, as python
	Transport http.RoundTripper
	Logf      func(format string, args ...any)
}

type Client struct {
	base  string
	token string
	http  *http.Client
	logf  func(format string, args ...any)
}

func New(apiBase, apiToken string, opts Options) *Client {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 8 * time.Second
	}
	transport := opts.Transport
	if transport == nil {
		// own transport per instance = own keep-alive pool, the
		// python client's one-connection-per-instance shape.
		transport = http.DefaultTransport.(*http.Transport).Clone()
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	return &Client{
		base:  strings.TrimRight(apiBase, "/"),
		token: apiToken,
		http:  &http.Client{Timeout: timeout, Transport: transport},
		logf:  logf,
	}
}

// httpError is a >=400 status: the connection is fine, keep it,
// never retry. mirrors python's RuntimeError branch.
type httpError struct{ status int }

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

func (c *Client) requestOnce(endpoint, method string, payload any) (any, error) {
	var body io.Reader
	if payload != nil {
		raw, err := marshalJSON(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.base+"/"+strings.TrimLeft(endpoint, "/"), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "irc-bouncer-daemon/1.0")
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		preview := string(raw)
		if len(preview) > 200 {
			preview = preview[:200]
		}
		c.logf("HTTP %d on %s %s: %s", resp.StatusCode, method, endpoint, preview)
		return nil, &httpError{status: resp.StatusCode}
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return map[string]any{"raw": string(raw), "status": resp.StatusCode}, nil
	}
	return decoded, nil
}

func (c *Client) request(endpoint, method string, payload any) (any, error) {
	res, err := c.requestOnce(endpoint, method, payload)
	if err == nil {
		return res, nil
	}
	if _, isHTTP := err.(*httpError); isHTTP {
		return nil, err
	}
	if method != "GET" {
		c.logf("Network error on %s %s: %v", method, endpoint, err)
		return nil, err
	}
	// stale keep-alive is the common case; one fresh attempt
	return c.requestOnce(endpoint, method, payload)
}

// marshalJSON without html escaping, so art lines and chat text
// ride verbatim (python json.dumps doesn't escape <, >, &).
func marshalJSON(payload any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Ingest posts a batch to /ingest, optionally with a users snapshot
// and/or status. users/status-only calls are real posts (membership
// change in a quiet channel; the heartbeat). all-empty is a no-op
// success. returns success, never an error, as python does.
func (c *Client) Ingest(events []*irc.Event, users map[string][]channelstate.User, status *irc.Status) bool {
	if len(events) == 0 && users == nil && status == nil {
		return true
	}
	if events == nil {
		events = []*irc.Event{}
	}
	payload := map[string]any{"events": events}
	if users != nil {
		payload["users"] = users
	}
	if status != nil {
		payload["status"] = status
	}
	if _, err := c.request("ingest", "POST", payload); err != nil {
		c.logf("Failed to post /ingest (%d events): %v", len(events), err)
		return false
	}
	return true
}

// OutboxItem is one queued outbound message. Raw keeps the whole
// dict, as python passes the item through as extra.
type OutboxItem struct {
	ID      string
	Channel string
	Text    string
	Kind    string
	TS      *float64
	Raw     map[string]any
}

func coerceString(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	default:
		// python would carry the non-string through and crash in
		// the send queue; coercing is a deliberate small divergence
		// (a stuck in-flight message helps nobody).
		return fmt.Sprint(v)
	}
}

func itemFromMap(m map[string]any) OutboxItem {
	item := OutboxItem{
		ID:      coerceString(m["id"]),
		Channel: coerceString(m["channel"]),
		Text:    coerceString(m["text"]),
		Kind:    coerceString(m["kind"]),
		Raw:     m,
	}
	if item.Kind == "" {
		item.Kind = "privmsg"
	}
	if ts, ok := m["ts"].(float64); ok {
		item.TS = &ts
	}
	return item
}

// GetOutbox polls /outbox. accepts a bare array or an envelope
// under messages/outbox/items/data. ok=false on failure so the
// poll loop can back off instead of hammering a rate-limited kv
// at fast cadence (dec 16: intermittent 502s under 300ms polls;
// the ws path is primary now, kv polling must be a good citizen).
func (c *Client) GetOutbox() ([]OutboxItem, bool) {
	res, err := c.request("outbox", "GET", nil)
	if err != nil {
		c.logf("Failed to poll /outbox: %v", err)
		return nil, false
	}
	var list []any
	switch v := res.(type) {
	case nil:
		return nil, true
	case []any:
		list = v
	case map[string]any:
		for _, keyName := range []string{"messages", "outbox", "items", "data"} {
			if arr, ok := v[keyName].([]any); ok {
				list = arr
				break
			}
		}
		if list == nil {
			c.logf("Unexpected response format from /outbox: %v", res)
			return nil, false
		}
	default:
		c.logf("Unexpected response format from /outbox: %v", res)
		return nil, false
	}
	items := make([]OutboxItem, 0, len(list))
	for _, entry := range list {
		if m, ok := entry.(map[string]any); ok {
			items = append(items, itemFromMap(m))
		}
	}
	return items, true
}

// Ack posts processed ids to /ack. empty is a no-op success.
func (c *Client) Ack(ids []string) bool {
	if len(ids) == 0 {
		return true
	}
	if _, err := c.request("ack", "POST", map[string]any{"ids": ids}); err != nil {
		c.logf("Failed to post /ack for ids %v: %v", ids, err)
		return false
	}
	return true
}
