package apiserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// session lifetime (oz dec 27 2026): 30d, sliding. daily use
// must never re-ask the passcode; only 30d idle expires. a
// legacy 24h token renews on its first authed request.
func TestSessionTTLAndSlidingRenewal(t *testing.T) {
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	srv := New(Options{
		PasscodeHash: hashOf("correct horse"),
		Secret:       "test-secret",
		State:        fakeState{},
		Now:          func() time.Time { return now },
	})
	if srv.opts.SessionTTL != 30*24*time.Hour {
		t.Fatalf("default SessionTTL = %v, want 30d", srv.opts.SessionTTL)
	}
	h := srv.Handler()

	// login mints a 30d session, cookie Max-Age to match
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/auth",
		strings.NewReader(`{"passcode":"correct horse"}`)))
	if rec.Code != 200 {
		t.Fatalf("auth status %d", rec.Code)
	}
	var body struct {
		Token string `json:"token"`
		Exp   int64  `json:"exp"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(30 * 24 * time.Hour).UnixMilli(); body.Exp != want {
		t.Fatalf("exp = %d, want %d (30d)", body.Exp, want)
	}
	if c := rec.Header().Get("Set-Cookie"); !strings.Contains(c, "Max-Age=2592000") {
		t.Fatalf("cookie Max-Age not 30d: %q", c)
	}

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
	if c := r.Header().Get("Set-Cookie"); !strings.Contains(c, "bouncer_session="+fresh) ||
		!strings.Contains(c, "Max-Age=2592000") {
		t.Fatalf("renewal cookie wrong: %q", c)
	}

	// cookie path renews too, and the renewed cookie then
	// carries a full ttl (no second renewal)
	r = get(legacy, true)
	if r.Code != 200 || r.Header().Get("X-Session-Token") == "" {
		t.Fatalf("cookie legacy not renewed: %d", r.Code)
	}
	if r2 := get(r.Header().Get("X-Session-Token"), true); r2.Code != 200 ||
		r2.Header().Get("X-Session-Token") != "" {
		t.Fatalf("renewed session renewed again: %d", r2.Code)
	}

	// expired stays expired — renewal never resurrects
	dead := srv.signSessionFor("oz", now.Add(-time.Hour))
	if r := get(dead, false); r.Code != 401 ||
		r.Header().Get("X-Session-Token") != "" {
		t.Fatalf("expired token: %d, want 401 no renewal", r.Code)
	}
}
