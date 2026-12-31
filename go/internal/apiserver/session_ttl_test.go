package apiserver

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// deck session lifetime (oz dec 27 2026): 30d, sliding. a
// legacy 24h deck token renews on its first authed request;
// scoped idp-minted tokens never slide (24h web session).
func TestSessionTTLAndSlidingRenewal(t *testing.T) {
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	srv := New(Options{
		Secret: "test-secret",
		State:  fakeState{},
		Now:    func() time.Time { return now },
	})
	if srv.opts.SessionTTL != 30*24*time.Hour {
		t.Fatalf("default SessionTTL = %v, want 30d", srv.opts.SessionTTL)
	}
	h := srv.Handler()
	body := struct {
		Token string
		Exp   int64
	}{Token: srv.signSessionFor("oz", now.Add(30*24*time.Hour)),
		Exp: now.Add(30 * 24 * time.Hour).UnixMilli()}
	_ = body.Exp

	get := func(token string, cookie bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/status", nil)
		if cookie {
			req.AddCookie(&http.Cookie{Name: "bouncer_session", Value: token})
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		return r
	}

	// fresh session: no renewal churn
	if r := get(body.Token, false); r.Code != 200 ||
		r.Header().Get("X-Session-Token") != "" {
		t.Fatalf("fresh token renewed or failed: %d %q", r.Code,
			r.Header().Get("X-Session-Token"))
	}

	// legacy 24h token with 1h left: renews to a full 30d,
	// bearer clients get the fresh token in headers
	legacy := srv.signSessionFor("oz", now.Add(time.Hour))
	r := get(legacy, false)
	if r.Code != 200 {
		t.Fatalf("legacy token status %d", r.Code)
	}
	fresh := r.Header().Get("X-Session-Token")
	if fresh == "" || srv.verifySession(fresh) != "oz" {
		t.Fatalf("no valid renewed token header: %q", fresh)
	}
	expHdr, err := strconv.ParseInt(r.Header().Get("X-Session-Exp"), 10, 64)
	if err != nil || expHdr != now.Add(30*24*time.Hour).UnixMilli() {
		t.Fatalf("X-Session-Exp = %q err=%v, want 30d out", r.Header().Get("X-Session-Exp"), err)
	}
	if c := r.Header().Get("Set-Cookie"); c != "" {
		t.Fatalf("renewal must not set a cookie: %q", c)
	}

	// old cookie transport is refused, renewal or not
	if r := get(legacy, true); r.Code != 401 {
		t.Fatalf("cookie legacy: %d, want 401", r.Code)
	}

	// scoped idp-minted token: works, never slides to 30d
	scoped := srv.signSessionClaims(sessionClaims{
		User: "oz", Principal: "principal-oz",
		Scopes: []string{scopeIRCRead, scopeIRCWrite}}, now.Add(time.Hour))
	if r := get(scoped, false); r.Code != 200 ||
		r.Header().Get("X-Session-Token") != "" {
		t.Fatalf("scoped token slid or failed: %d %q", r.Code,
			r.Header().Get("X-Session-Token"))
	}

	// expired stays expired — renewal never resurrects
	dead := srv.signSessionFor("oz", now.Add(-time.Hour))
	if r := get(dead, false); r.Code != 401 ||
		r.Header().Get("X-Session-Token") != "" {
		t.Fatalf("expired token: %d, want 401 no renewal", r.Code)
	}
}
