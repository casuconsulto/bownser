package apiserver

// unified-auth scoped tokens (slice 2 cluster E): hardchats
// mints {user, scopes, principal} for the caller's mapped
// account. member A cannot act as account B, read-only
// cannot write, accounts:admin administers, legacy deck
// tokens (no scopes claim) keep full session auth.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func scopedServer(t *testing.T, cmds *[]Command) *Server {
	t.Helper()
	return New(Options{
		Secret: "test-secret", MachineToken: "machine-tok",
		DefaultUser: "oz", DefaultServer: "ircd.chat",
		AdminUsers: []string{"oz"}, KnownUsers: []string{"oz", "alice", "bob"},
		State: fakeUserState{},
		OnCommand: func(cmd Command) error {
			*cmds = append(*cmds, cmd)
			return nil
		},
		OnUserState: func(actor, user string, enabled bool) error { return nil },
	})
}

func scopedReq(t *testing.T, s *Server, method, path, token, body string) int {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestScopedTokenMatrix(t *testing.T) {
	var cmds []Command
	s := scopedServer(t, &cmds)
	exp := time.Now().Add(time.Hour)
	aliceRW := s.signSessionClaims(sessionClaims{User: "alice",
		Principal: "principal-a", Scopes: []string{scopeIRCRead, scopeIRCWrite}}, exp)
	bobRO := s.signSessionClaims(sessionClaims{User: "bob",
		Principal: "principal-b", Scopes: []string{scopeIRCRead}}, exp)
	admin := s.signSessionClaims(sessionClaims{User: "oz",
		Principal: "principal-oz",
		Scopes:    []string{scopeIRCRead, scopeIRCWrite, scopeAccountsAdmin}}, exp)
	deck := s.signSessionFor("oz", exp)

	// alice reads + sends as alice
	if code := scopedReq(t, s, "GET", "/conversations", aliceRW, ""); code != 200 {
		t.Fatalf("alice conversations: %d", code)
	}
	if code := scopedReq(t, s, "POST", "/send", aliceRW,
		`{"conversation":"irc:alice:ircd.chat:#tcpdirect","text":"hi"}`); code != 200 {
		t.Fatalf("alice send own: %d", code)
	}
	// alice cannot send as bob, cannot view bob, cannot admin
	if code := scopedReq(t, s, "POST", "/send", aliceRW,
		`{"conversation":"irc:bob:ircd.chat:#tcpdirect","text":"hi"}`); code != 403 {
		t.Fatalf("alice send as bob: %d, want 403", code)
	}
	if code := scopedReq(t, s, "GET", "/conversations?user=bob", aliceRW, ""); code != 403 {
		t.Fatalf("alice view bob: %d, want 403", code)
	}
	if code := scopedReq(t, s, "POST", "/user-state", aliceRW,
		`{"user":"bob","enabled":false}`); code != 403 {
		t.Fatalf("alice user-state: %d, want 403", code)
	}
	for _, cmd := range cmds {
		if cmd.User != "alice" {
			t.Fatalf("command acted as %q, want alice", cmd.User)
		}
	}
	// bob read-only: reads ok, writes denied by scope
	if code := scopedReq(t, s, "GET", "/status", bobRO, ""); code != 200 {
		t.Fatalf("bob status: %d", code)
	}
	if code := scopedReq(t, s, "POST", "/send", bobRO,
		`{"conversation":"irc:bob:ircd.chat:#tcpdirect","text":"hi"}`); code != 403 {
		t.Fatalf("bob send: %d, want 403", code)
	}
	if code := scopedReq(t, s, "PUT", "/state/layout", bobRO, `{}`); code != 403 {
		t.Fatalf("bob state write: %d, want 403", code)
	}
	// admin scope: view other + user-state
	if code := scopedReq(t, s, "GET", "/conversations?user=bob", admin, ""); code != 200 {
		t.Fatalf("admin view bob: %d", code)
	}
	if code := scopedReq(t, s, "POST", "/user-state", admin,
		`{"user":"bob","enabled":false}`); code != 200 {
		t.Fatalf("admin user-state: %d", code)
	}
	// legacy deck token: full session, still works
	if code := scopedReq(t, s, "GET", "/status", deck, ""); code != 200 {
		t.Fatalf("deck status: %d", code)
	}
	if code := scopedReq(t, s, "POST", "/send", deck,
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","text":"hi"}`); code != 200 {
		t.Fatalf("deck send: %d", code)
	}
	// old cookie transport refused for scoped tokens too
	req := httptest.NewRequest("GET", "/status", nil)
	req.AddCookie(&http.Cookie{Name: "bouncer_session", Value: aliceRW})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("scoped cookie: %d, want 401", rec.Code)
	}
}
