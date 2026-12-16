package apiserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// f24: cors for the hardchats origin, ws subprotocol bearer,
// /recent, session user identity.

type recentState struct{ fakeState }

func (recentState) Recent(conv string, limit int) (any, bool) {
	if conv != "irc:ircd.chat:#tcpdirect" {
		return nil, false
	}
	return []map[string]any{{"id": "1", "text": "hi"}}, true
}

func TestCORSPreflightAndHeaders(t *testing.T) {
	srv := New(Options{PasscodeHash: hashOf("pw"), Secret: "s3cret", State: recentState{}})
	h := srv.Handler()

	req := httptest.NewRequest("OPTIONS", "/status", nil)
	req.Header.Set("Origin", "https://hardchats.casuconsulto.click")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "authorization")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 204 {
		t.Fatalf("preflight = %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://hardchats.casuconsulto.click" {
		t.Fatalf("acao = %q", got)
	}
	if rec.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("credentials must not be allowed (bearer only)")
	}

	// evil origin: no cors headers, preflight not answered
	req = httptest.NewRequest("OPTIONS", "/status", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("evil origin got cors")
	}

	// authed actual request carries acao; unauthed still 401
	token := srv.signSession(time.Now().Add(time.Hour))
	req = httptest.NewRequest("GET", "/status", nil)
	req.Header.Set("Origin", "https://hardchats.preview.casuconsulto.click")
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Access-Control-Allow-Origin") == "" {
		t.Fatalf("authed cors = %d acao=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}
	req = httptest.NewRequest("GET", "/status", nil)
	req.Header.Set("Origin", "https://hardchats.casuconsulto.click")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("unauthed with origin = %d, want 401", rec.Code)
	}
}

func TestSubprotocolBearerAndUser(t *testing.T) {
	srv := New(Options{PasscodeHash: hashOf("pw"), Secret: "s3cret", MachineToken: "mtok"})
	token := srv.signSession(time.Now().Add(time.Hour))

	req := httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Sec-WebSocket-Protocol", "bownser.bearer, "+token)
	if u := srv.authedUser(req); u != "oz" {
		t.Fatalf("subprotocol user = %q", u)
	}
	req = httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Sec-WebSocket-Protocol", "bownser.bearer, forged.token")
	if u := srv.authedUser(req); u != "" {
		t.Fatalf("forged subprotocol user = %q", u)
	}
	req = httptest.NewRequest("GET", "/status", nil)
	req.Header.Set("Authorization", "Bearer mtok")
	if u := srv.authedUser(req); u != "machine" {
		t.Fatalf("machine user = %q", u)
	}
}

func TestRecentEndpoint(t *testing.T) {
	srv := New(Options{PasscodeHash: hashOf("pw"), Secret: "s3cret", State: recentState{}})
	h := srv.Handler()
	token := srv.signSession(time.Now().Add(time.Hour))
	get := func(path string, authed bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if authed {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := get("/recent?conversation=irc:ircd.chat:%23tcpdirect", false); rec.Code != 401 {
		t.Fatalf("unauthed recent = %d", rec.Code)
	}
	rec := get("/recent?conversation=irc:ircd.chat:%23tcpdirect&limit=10", true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"hi"`) {
		t.Fatalf("recent = %d %s", rec.Code, rec.Body)
	}
	if rec := get("/recent?conversation=irc:ircd.chat:%23nope", true); rec.Code != 404 {
		t.Fatalf("unknown recent = %d", rec.Code)
	}
	if rec := get("/recent", true); rec.Code != 400 {
		t.Fatalf("missing conversation = %d", rec.Code)
	}
	if rec := get("/recent?conversation=x&limit=abc", true); rec.Code != 400 {
		t.Fatalf("bad limit = %d", rec.Code)
	}
	var _ = http.MethodGet
}
