package apiserver

// f34 slice 1 endpoint: POST /complete + prefs, session-user
// scoped, cross-user 403, default off, machine has no corpus.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ozmos343/bownser/go/internal/complete"
)

type fakeCompleteModel struct{ reply string }

func (f fakeCompleteModel) Complete(ctx context.Context, user, prompt string) (string, error) {
	return f.reply, nil
}

func f34Server(t *testing.T) *Server {
	t.Helper()
	svc, err := complete.NewService(complete.Options{
		Dir:   t.TempDir(),
		Model: fakeCompleteModel{reply: " sense"},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetCorpus("oz", []string{"yeah that makes sense to me"})
	svc.SetCorpus("tacitus", []string{"yeah that makes sense to me"})
	return New(Options{
		PasscodeHash: hashOf("hunter2"),
		Secret:       "s3cret",
		MachineToken: "machine-tok",
		UserTokens:   map[string]string{"tacitus": "tacitus-tok"},
		DefaultUser:  "oz", DefaultServer: "ircd.chat",
		AdminUsers: []string{"oz"}, MCPUser: "oz",
		KnownUsers: []string{"oz", "tacitus"},
		State:      fakeUserState{},
		Complete:   svc,
	})
}

func f34Req(t *testing.T, s *Server, method, path, token, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var data map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &data)
	return rec.Code, data
}

func ozSession(t *testing.T, s *Server) string {
	t.Helper()
	code, data := f34Req(t, s, "POST", "/auth", "", `{"passcode":"hunter2"}`)
	if code != 200 {
		t.Fatalf("auth = %d %+v", code, data)
	}
	return data["token"].(string)
}

func TestCompleteUnauthed401(t *testing.T) {
	s := f34Server(t)
	code, _ := f34Req(t, s, "POST", "/complete", "",
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","prefix":"yeah that makes","mode":"inline"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthed /complete = %d, want 401", code)
	}
}

func TestCompleteDefaultOffThenPrefsOptIn(t *testing.T) {
	s := f34Server(t)
	oz := ozSession(t, s)
	body := `{"conversation":"irc:oz:ircd.chat:#tcpdirect","prefix":"yeah that makes","mode":"inline"}`
	code, data := f34Req(t, s, "POST", "/complete", oz, body)
	if code != 200 || data["completion"] != "" || data["source"] != "none" {
		t.Fatalf("default-off complete = %d %+v", code, data)
	}
	code, data = f34Req(t, s, "GET", "/complete/prefs", oz, "")
	if code != 200 || data["enabled"] != false || data["available"] != true {
		t.Fatalf("prefs = %d %+v", code, data)
	}
	code, data = f34Req(t, s, "POST", "/complete/prefs", oz, `{"enabled":true}`)
	if code != 200 || data["enabled"] != true {
		t.Fatalf("opt-in = %d %+v", code, data)
	}
	code, data = f34Req(t, s, "POST", "/complete", oz, body)
	if code != 200 || data["ok"] != true || data["completion"] != " sense" || data["source"] != "model" {
		t.Fatalf("opted-in complete = %d %+v", code, data)
	}
}

func TestCompleteCrossUser403(t *testing.T) {
	s := f34Server(t)
	// tacitus asking in oz's conversation
	code, _ := f34Req(t, s, "POST", "/complete", "tacitus-tok",
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","prefix":"yeah that makes","mode":"inline"}`)
	if code != http.StatusForbidden {
		t.Fatalf("cross-user conversation = %d, want 403", code)
	}
	// tacitus naming oz as the corpus user
	code, _ = f34Req(t, s, "POST", "/complete", "tacitus-tok",
		`{"user":"oz","prefix":"yeah that makes","mode":"inline"}`)
	if code != http.StatusForbidden {
		t.Fatalf("cross-user user field = %d, want 403", code)
	}
	// tacitus flipping oz's prefs
	code, _ = f34Req(t, s, "POST", "/complete/prefs", "tacitus-tok",
		`{"user":"oz","enabled":true}`)
	if code != http.StatusForbidden {
		t.Fatalf("cross-user prefs = %d, want 403", code)
	}
	// machine has no own corpus
	code, _ = f34Req(t, s, "POST", "/complete", "machine-tok",
		`{"prefix":"yeah that makes","mode":"inline"}`)
	if code != http.StatusForbidden {
		t.Fatalf("machine complete = %d, want 403", code)
	}
}

func TestCompleteValidation(t *testing.T) {
	s := f34Server(t)
	oz := ozSession(t, s)
	code, _ := f34Req(t, s, "POST", "/complete", oz,
		`{"prefix":"yeah that makes","mode":"reply"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("reply mode slice1 = %d, want 400", code)
	}
	code, data := f34Req(t, s, "POST", "/complete", oz,
		`{"prefix":"","mode":"inline"}`)
	if code != 200 || data["completion"] != "" {
		t.Fatalf("empty prefix = %d %+v", code, data)
	}
}
