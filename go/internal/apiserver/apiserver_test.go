package apiserver

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeState struct{}

func (fakeState) Status() Status {
	return Status{Nick: "oz", Server: "irc.example", Connected: true, Version: "test"}
}
func (fakeState) Conversations() []Conversation {
	return []Conversation{
		{ID: "irc:irc.example:#tcpdirect", Protocol: "irc", Server: "irc.example", Channel: "#tcpdirect", Users: 3},
		{ID: "irc:irc.example:alice", Protocol: "irc", Server: "irc.example", Channel: "alice", Users: 1, DM: true},
	}
}

func hashOf(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func testServer(t *testing.T, mutate func(*Options)) *httptest.Server {
	t.Helper()
	opts := Options{
		Secret:       "test-secret",
		MachineToken: "machine-token-123",
		State:        fakeState{},
		DefaultUser:  "oz",
		AdminUsers:   []string{"oz"},
	}
	if mutate != nil {
		mutate(&opts)
	}
	srv := httptest.NewServer(New(opts).Handler())
	t.Cleanup(srv.Close)
	return srv
}

// authToken mints a legacy deck session token directly
// (passcode login is gone; deck tokens keep working).
func authToken(t *testing.T, base string) string {
	t.Helper()
	srv := New(Options{Secret: "test-secret", DefaultUser: "oz"})
	return srv.signSessionFor("oz", time.Now().Add(time.Hour))
}

func get(t *testing.T, url, bearer string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestPasscodeLoginRemoved(t *testing.T) {
	srv := testServer(t, nil)
	for _, body := range []string{`{"passcode":"correct horse"}`, `{"passcode":"wrong"}`} {
		resp, err := http.Post(srv.URL+"/auth", "application/json",
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 410 {
			t.Fatalf("passcode login: %d, want 410", resp.StatusCode)
		}
	}
	// passkey endpoints are gone too (401 unauthed, never mint)
	resp, err := http.Post(srv.URL+"/auth/passkey/options",
		"application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("passkey options: %d, want 401", resp.StatusCode)
	}
}

func TestFailClosedNoSecret(t *testing.T) {
	srv := testServer(t, func(o *Options) { o.Secret = ""; o.MachineToken = "" })
	resp, err := http.Post(srv.URL+"/auth", "application/json", strings.NewReader(`{"passcode":"correct horse"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Fatal("issued token with no secret configured")
	}
	if r := get(t, srv.URL+"/status", "anything"); r.StatusCode != 401 {
		t.Fatalf("status with no secret: %d", r.StatusCode)
	}
}

func TestEveryEndpointAuthed(t *testing.T) {
	srv := testServer(t, nil)
	tok := authToken(t, srv.URL)
	for _, path := range []string{"/health", "/status", "/conversations"} {
		if r := get(t, srv.URL+path, ""); r.StatusCode != 401 {
			t.Fatalf("%s no token: %d", path, r.StatusCode)
		}
		if r := get(t, srv.URL+path, "bogus.token"); r.StatusCode != 401 {
			t.Fatalf("%s wrong token: %d", path, r.StatusCode)
		}
		if r := get(t, srv.URL+path, tok); r.StatusCode != 200 {
			t.Fatalf("%s session token: %d", path, r.StatusCode)
		}
		if r := get(t, srv.URL+path, "machine-token-123"); r.StatusCode != 200 {
			t.Fatalf("%s machine token: %d", path, r.StatusCode)
		}
		if r := get(t, srv.URL+path, "machine-token-124"); r.StatusCode != 401 {
			t.Fatalf("%s wrong machine token: %d", path, r.StatusCode)
		}
	}
	// old bouncer_session cookie is never accepted
	req, _ := http.NewRequest("GET", srv.URL+"/status", nil)
	req.AddCookie(&http.Cookie{Name: "bouncer_session", Value: tok})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("cookie auth: %d, want 401", resp.StatusCode)
	}
}

func TestHardchatsSessionShapeAndTamper(t *testing.T) {
	srv := testServer(t, nil)
	exp := time.Now().Add(time.Hour).UnixMilli()
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"v":1,"exp":%d}`, exp)))
	mac := hmac.New(sha256.New, []byte("test-secret"))
	mac.Write([]byte(payload))
	tok := payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if r := get(t, srv.URL+"/status", tok); r.StatusCode != 200 {
		t.Fatalf("hardchats-shaped token: %d", r.StatusCode)
	}
	if r := get(t, srv.URL+"/status", tok+"x"); r.StatusCode != 401 {
		t.Fatalf("tampered token: %d", r.StatusCode)
	}
	// expired
	exp = time.Now().Add(-time.Hour).UnixMilli()
	payload = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"v":1,"exp":%d}`, exp)))
	mac = hmac.New(sha256.New, []byte("test-secret"))
	mac.Write([]byte(payload))
	tok = payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if r := get(t, srv.URL+"/status", tok); r.StatusCode != 401 {
		t.Fatalf("expired token: %d", r.StatusCode)
	}
}

func TestRateLimitAuth(t *testing.T) {
	srv := testServer(t, func(o *Options) { o.AuthLimitPerMinute = 3 })
	codes := []int{}
	for i := 0; i < 5; i++ {
		resp, err := http.Post(srv.URL+"/auth", "application/json", strings.NewReader(`{"passcode":"wrong"}`))
		if err != nil {
			t.Fatal(err)
		}
		codes = append(codes, resp.StatusCode)
		if resp.StatusCode == 429 && resp.Header.Get("Retry-After") == "" {
			t.Fatal("429 without Retry-After")
		}
		resp.Body.Close()
	}
	if codes[4] != 429 {
		t.Fatalf("codes %v, want last 429", codes)
	}
}

func TestConversationsNamespaced(t *testing.T) {
	srv := testServer(t, nil)
	tok := authToken(t, srv.URL)
	r := get(t, srv.URL+"/conversations", tok)
	var body struct {
		Conversations []Conversation `json:"conversations"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Conversations) != 2 || body.Conversations[0].ID != "irc:irc.example:#tcpdirect" {
		t.Fatalf("conversations %+v", body.Conversations)
	}
}

func TestUnknownPathAuthed404Unauthed401(t *testing.T) {
	srv := testServer(t, nil)
	if r := get(t, srv.URL+"/nope", ""); r.StatusCode != 401 {
		t.Fatalf("unauthed unknown: %d", r.StatusCode)
	}
	tok := authToken(t, srv.URL)
	if r := get(t, srv.URL+"/nope", tok); r.StatusCode != 404 {
		t.Fatalf("authed unknown: %d", r.StatusCode)
	}
}

// dec 16 2026 vercel-exit: dedicated casu-mcp bouncer token acts
// as the primary user; wrong token still 401.
func TestMCPTokenActsAsPrimary(t *testing.T) {
	srv := testServer(t, func(o *Options) {
		o.MCPToken = "mcp-token-456"
		o.DefaultUser = "oz"
		o.AdminUsers = []string{"oz"}
	})
	resp := get(t, srv.URL+"/status", "mcp-token-456")
	if resp.StatusCode != 200 {
		t.Fatalf("mcp token status %d want 200", resp.StatusCode)
	}
	var body struct {
		User string `json:"user"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.User != "oz" {
		t.Errorf("mcp token user %q want oz", body.User)
	}
	resp = get(t, srv.URL+"/status", "mcp-token-wrong")
	if resp.StatusCode != 401 {
		t.Errorf("wrong mcp token status %d want 401", resp.StatusCode)
	}
}
