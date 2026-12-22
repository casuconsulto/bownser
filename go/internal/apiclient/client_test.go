// f6/f7 api client, translated from tests/test_http_client.py.
// httptest + fake transports only; never the real api.
package apiclient

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/casuconsulto/bownser/go/internal/channelstate"
	"github.com/casuconsulto/bownser/go/internal/irc"
)

type recorded struct {
	mu     sync.Mutex
	method string
	path   string
	query  string
	auth   string
	ua     string
	ctype  string
	body   []byte
	calls  int
}

func (r *recorded) handler(status int, respBody string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.method, r.path, r.query = req.Method, req.URL.Path, req.URL.RawQuery
		r.auth = req.Header.Get("Authorization")
		r.ua = req.Header.Get("User-Agent")
		r.ctype = req.Header.Get("Content-Type")
		r.body = body
		r.calls++
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, respBody)
	}
}

func TestIngestSuccess(t *testing.T) {
	rec := &recorded{}
	srv := httptest.NewServer(rec.handler(200, `{"success":true,"count":2}`))
	defer srv.Close()
	client := New(srv.URL+"/api/bouncer", "test-token", Options{})
	events := []*irc.Event{
		{ID: "ev1", Type: "privmsg", Channel: "#chan", Text: "hi"},
		{ID: "ev2", Type: "join", Channel: "#chan"},
	}
	if !client.Ingest(events, nil, nil) {
		t.Fatal("ingest failed")
	}
	if rec.method != "POST" || rec.path != "/api/bouncer/ingest" {
		t.Fatalf("%s %s", rec.method, rec.path)
	}
	if rec.auth != "Bearer test-token" {
		t.Fatalf("auth = %q", rec.auth)
	}
	if rec.ua != "irc-bouncer-daemon/1.0" || rec.ctype != "application/json" {
		t.Fatalf("ua=%q ctype=%q", rec.ua, rec.ctype)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.body, &payload); err != nil {
		t.Fatal(err)
	}
	gotEvents, _ := payload["events"].([]any)
	if len(gotEvents) != 2 {
		t.Fatalf("payload = %s", rec.body)
	}
	if _, ok := payload["users"]; ok {
		t.Fatal("users present when nil")
	}
	if _, ok := payload["status"]; ok {
		t.Fatal("status present when nil")
	}
}

func TestIngestWithUsersAndStatus(t *testing.T) {
	rec := &recorded{}
	srv := httptest.NewServer(rec.handler(200, `{"ok":true}`))
	defer srv.Close()
	client := New(srv.URL, "", Options{})
	users := map[string][]channelstate.User{
		"#chan": {{Nick: "alice", Modes: "o", Prefix: "@"}},
	}
	if !client.Ingest(nil, users, &irc.Status{Nick: "oz", Server: "ircd.chat"}) {
		t.Fatal("ingest failed")
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.body, &payload); err != nil {
		t.Fatal(err)
	}
	if ev, _ := payload["events"].([]any); len(ev) != 0 {
		t.Fatalf("events = %v, want []", payload["events"])
	}
	if !strings.Contains(string(rec.body), `"users":{"#chan":[{"nick":"alice","modes":"o","prefix":"@"}]}`) {
		t.Fatalf("users shape = %s", rec.body)
	}
	if !strings.Contains(string(rec.body), `"status":{"nick":"oz","server":"ircd.chat"}`) {
		t.Fatalf("status shape = %s", rec.body)
	}
	if rec.auth != "" {
		t.Fatalf("auth sent with empty token: %q", rec.auth)
	}
}

func TestIngestStatusOnlyStillPosts(t *testing.T) {
	rec := &recorded{}
	srv := httptest.NewServer(rec.handler(200, `{"ok":true}`))
	defer srv.Close()
	client := New(srv.URL, "tok", Options{})
	if !client.Ingest(nil, nil, &irc.Status{Nick: "oz", Server: "ircd.chat"}) {
		t.Fatal("heartbeat ingest failed")
	}
	if rec.calls != 1 {
		t.Fatal("status-only ingest was swallowed as no-op")
	}
}

func TestIngestEmptyNoStatusIsNoop(t *testing.T) {
	rec := &recorded{}
	srv := httptest.NewServer(rec.handler(200, `{"ok":true}`))
	defer srv.Close()
	client := New(srv.URL, "tok", Options{})
	if !client.Ingest(nil, nil, nil) {
		t.Fatal("empty ingest should succeed as no-op")
	}
	if rec.calls != 0 {
		t.Fatal("empty ingest posted")
	}
}

type flakyTransport struct {
	calls   atomic.Int32
	failFor int32
	handler http.Handler
}

func (f *flakyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	n := f.calls.Add(1)
	if n <= f.failFor {
		return nil, errors.New("connection refused")
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestIngestFailurePostNeverRetries(t *testing.T) {
	ft := &flakyTransport{failFor: 100, handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) })}
	client := New("https://test.invalid/api/bouncer", "tok", Options{Transport: ft})
	if client.Ingest([]*irc.Event{{ID: "ev1"}}, nil, nil) {
		t.Fatal("ingest succeeded against dead transport")
	}
	if ft.calls.Load() != 1 {
		t.Fatalf("POST attempted %d times, want 1 (server may already have it)", ft.calls.Load())
	}
}

func TestGetOutboxArrayAndEnvelope(t *testing.T) {
	bodies := []string{
		`[{"id":"m1","channel":"#c","text":"hello","kind":"privmsg"}]`,
		`{"messages":[{"id":"m2","channel":"#c","text":"yo"}]}`,
		`{"outbox":[{"id":"m3","channel":"#c","text":"yo"}]}`,
		`{"items":[{"id":"m4","channel":"#c","text":"yo"}]}`,
		`{"data":[{"id":"m5","channel":"#c","text":"yo"}]}`,
	}
	for i, body := range bodies {
		rec := &recorded{}
		srv := httptest.NewServer(rec.handler(200, body))
		client := New(srv.URL+"/api/bouncer", "tok", Options{})
		items, _ := client.GetOutbox()
		srv.Close()
		if len(items) != 1 {
			t.Fatalf("body %d: %d items", i, len(items))
		}
		if items[0].Channel != "#c" || items[0].Text == "" {
			t.Fatalf("body %d: item %+v", i, items[0])
		}
		if rec.method != "GET" || rec.path != "/api/bouncer/outbox" {
			t.Fatalf("%s %s", rec.method, rec.path)
		}
	}
}

func TestGetOutboxUnexpectedFormat(t *testing.T) {
	for _, body := range []string{`{"nope":1}`, `not json`, ``, `42`} {
		rec := &recorded{}
		srv := httptest.NewServer(rec.handler(200, body))
		client := New(srv.URL, "tok", Options{})
		items, _ := client.GetOutbox()
		srv.Close()
		if len(items) != 0 {
			t.Fatalf("body %q -> %v items", body, items)
		}
	}
}

func TestAckSuccessAndEmptyNoop(t *testing.T) {
	rec := &recorded{}
	srv := httptest.NewServer(rec.handler(200, `{"success":true,"acked":2}`))
	defer srv.Close()
	client := New(srv.URL+"/api/bouncer", "tok", Options{})
	if !client.Ack(nil) {
		t.Fatal("empty ack failed")
	}
	if rec.calls != 0 {
		t.Fatal("empty ack posted")
	}
	if !client.Ack([]string{"m1", "m2"}) {
		t.Fatal("ack failed")
	}
	if rec.method != "POST" || rec.path != "/api/bouncer/ack" {
		t.Fatalf("%s %s", rec.method, rec.path)
	}
	if string(rec.body) != `{"ids":["m1","m2"]}` {
		t.Fatalf("ack body = %s", rec.body)
	}
}

func TestConnectionReusedAcrossRequests(t *testing.T) {
	var conns atomic.Int32
	rec := &recorded{}
	srv := httptest.NewUnstartedServer(rec.handler(200, `{"items":[]}`))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	client := New(srv.URL, "tok", Options{})
	client.GetOutbox()
	client.GetOutbox()
	client.Ack([]string{"m1"})
	if conns.Load() != 1 {
		t.Fatalf("%d connections for 3 requests, want keep-alive 1", conns.Load())
	}
}

func TestGetRetriesOnceOnStaleConnection(t *testing.T) {
	ft := &flakyTransport{failFor: 1, handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"items":[]}`) })}
	client := New("https://test.invalid/api/bouncer", "tok", Options{Transport: ft})
	items, _ := client.GetOutbox()
	if len(items) != 0 {
		t.Fatalf("items = %v", items)
	}
	if ft.calls.Load() != 2 {
		t.Fatalf("GET attempted %d times, want retry once = 2", ft.calls.Load())
	}
}

func TestHTTPErrorStatusNoRetry(t *testing.T) {
	rec := &recorded{}
	srv := httptest.NewServer(rec.handler(401, `{"error":"no"}`))
	defer srv.Close()
	client := New(srv.URL, "tok", Options{})
	if items, _ := client.GetOutbox(); len(items) != 0 {
		t.Fatalf("items = %v", items)
	}
	if rec.calls != 1 {
		t.Fatalf("error status retried: %d calls", rec.calls)
	}
	if client.Ingest([]*irc.Event{{ID: "x"}}, nil, nil) {
		t.Fatal("ingest succeeded on 401")
	}
	if client.Ack([]string{"m1"}) {
		t.Fatal("ack succeeded on 401")
	}
}

func TestGetOutboxWaitSendsWaitParam(t *testing.T) {
	rec := &recorded{}
	srv := httptest.NewServer(rec.handler(200, `{"items":[],"waited_ms":25000}`))
	defer srv.Close()
	client := New(srv.URL+"/api/bouncer", "tok", Options{})
	items, ok := client.GetOutboxWait(25)
	if !ok || len(items) != 0 {
		t.Fatalf("items=%v ok=%v", items, ok)
	}
	if rec.path != "/api/bouncer/outbox" || rec.query != "wait=25" {
		t.Fatalf("%s?%s, want outbox?wait=25", rec.path, rec.query)
	}
	// wait=0 is the plain peek: no query at all
	client.GetOutbox()
	if rec.query != "" {
		t.Fatalf("peek query %q, want empty", rec.query)
	}
}
