package apiserver

// f27 auth scoping + f33 query endpoint (ptest multi-user /
// sent-ledger). oz session = oz; tacitus per-user token reads
// only tacitus; machine unchanged; oz cannot send as tacitus.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/casuconsulto/bownser/go/internal/sentledger"
)

type fakeUserState struct{}

func (fakeUserState) Status() Status {
	return Status{Nick: "oz", Server: "ircd.chat", Connected: true}
}
func (fakeUserState) Conversations() []Conversation {
	return fakeUserState{}.ConversationsFor("oz")
}
func (fakeUserState) StatusFor(user string) Status {
	servers := []ServerStatus{
		{User: "oz", Server: "ircd.chat", Nick: "oz", Connected: true, Enabled: true},
		{User: "tacitus", Server: "ircd.chat", Nick: "tacitus", Connected: false, Enabled: false},
	}
	if user != "oz" && user != "machine" {
		servers = servers[1:]
	}
	return Status{Nick: "oz", Server: "ircd.chat", Connected: true,
		User: user, Servers: servers}
}
func (fakeUserState) ConversationsFor(user string) []Conversation {
	all := []Conversation{
		{ID: "irc:oz:ircd.chat:#tcpdirect", Protocol: "irc", User: "oz",
			Server: "ircd.chat", Channel: "#tcpdirect", UI: true},
		{ID: "irc:tacitus:ircd.chat:#hardchats-test", Protocol: "irc",
			User: "tacitus", Server: "ircd.chat", Channel: "#hardchats-test", UI: true},
	}
	if user == "machine" {
		return all
	}
	var out []Conversation
	for _, c := range all {
		if c.User == user {
			out = append(out, c)
		}
	}
	return out
}
func (fakeUserState) Users(conversation string) ([]User, bool) {
	return []User{{Nick: "alice"}}, true
}
func (fakeUserState) Recent(conversation string, limit int) (any, bool) {
	return []any{}, true
}

func f27Server(t *testing.T) (*Server, *[]Command) {
	t.Helper()
	var cmds []Command
	ledger, err := sentledger.Open(filepath.Join(t.TempDir(), "ledger"),
		sentledger.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(sentledger.Record{User: "oz",
		Server: "ircd.chat", Channel: "#tcpdirect", Text: "oz said this",
		Source: "ws", OutboxID: "ws:1", TS: 1000}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(sentledger.Record{User: "tacitus",
		Server: "ircd.chat", Channel: "#hardchats-test", Text: "tacitus said this",
		Source: "api", OutboxID: "api:1", TS: 1000}); err != nil {
		t.Fatal(err)
	}
	s := New(Options{
		PasscodeHash: hashOf("hunter2"),
		Secret:       "test-secret",
		MachineToken: "machine-tok",
		UserTokens:   map[string]string{"tacitus": "tacitus-tok"},
		DefaultUser:  "oz", DefaultServer: "ircd.chat", AdminUsers: []string{"oz"}, MCPUser: "oz",
		KnownUsers: []string{"oz", "tacitus"},
		State:      fakeUserState{},
		Ledger:     ledger,
		OnCommand: func(cmd Command) error {
			cmds = append(cmds, cmd)
			return nil
		},
	})
	return s, &cmds
}

func doReq(t *testing.T, s *Server, method, path, token, body string) (int, map[string]any) {
	t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func ozToken(t *testing.T, s *Server) string {
	t.Helper()
	code, body := doReq(t, s, "POST", "/auth", "", `{"passcode":"hunter2"}`)
	if code != 200 {
		t.Fatalf("auth code %d body %v", code, body)
	}
	return body["token"].(string)
}

func TestF27AuthScoping(t *testing.T) {
	s, cmds := f27Server(t)
	oz := ozToken(t, s)

	// conversations filtered per user
	_, body := doReq(t, s, "GET", "/conversations", oz, "")
	if got := len(body["conversations"].([]any)); got != 1 {
		t.Fatalf("oz conversations = %d, want 1: %v", got, body)
	}
	_, body = doReq(t, s, "GET", "/conversations", "tacitus-tok", "")
	convs := body["conversations"].([]any)
	if len(convs) != 1 || convs[0].(map[string]any)["user"] != "tacitus" {
		t.Fatalf("tacitus conversations wrong: %v", body)
	}
	_, body = doReq(t, s, "GET", "/conversations", "machine-tok", "")
	if got := len(body["conversations"].([]any)); got != 2 {
		t.Fatalf("machine conversations = %d, want 2", got)
	}

	// status servers scoped
	_, body = doReq(t, s, "GET", "/status", "tacitus-tok", "")
	if got := len(body["servers"].([]any)); got != 1 {
		t.Fatalf("tacitus status servers = %d, want 1: %v", got, body)
	}
	_, body = doReq(t, s, "GET", "/status", oz, "")
	if got := len(body["servers"].([]any)); got != 2 {
		t.Fatalf("oz status servers = %d, want 2", got)
	}

	// tacitus cannot read oz conversations; oz cannot read/send tacitus
	for _, path := range []string{
		"/users?conversation=irc:oz:ircd.chat:#tcpdirect",
		"/recent?conversation=irc:oz:ircd.chat:#tcpdirect",
		"/history?conversation=irc:oz:ircd.chat:#tcpdirect",
		"/search?q=hi",
	} {
		if code, _ := doReq(t, s, "GET", path, "tacitus-tok", ""); code != 403 {
			t.Errorf("tacitus GET %s = %d, want 403", path, code)
		}
	}
	// legacy alias id is oz's: tacitus refused, oz allowed
	if code, _ := doReq(t, s, "GET",
		"/users?conversation=irc:ircd.chat:#tcpdirect", "tacitus-tok", ""); code != 403 {
		t.Errorf("tacitus legacy-alias read = %d, want 403", code)
	}
	if code, _ := doReq(t, s, "GET",
		"/users?conversation=irc:ircd.chat:#tcpdirect", oz, ""); code != 200 {
		t.Errorf("oz legacy-alias read = %d, want 200", code)
	}
	// api send: oz as tacitus refused, tacitus as tacitus ok, source api
	code, _ := doReq(t, s, "POST", "/send", oz,
		`{"conversation":"irc:tacitus:ircd.chat:#hardchats-test","text":"hi"}`)
	if code != 403 {
		t.Errorf("oz send as tacitus = %d, want 403", code)
	}
	code, body = doReq(t, s, "POST", "/send", "tacitus-tok",
		`{"conversation":"irc:tacitus:ircd.chat:#hardchats-test","text":"hi","client_id":"c1"}`)
	if code != 200 || len(*cmds) != 1 || (*cmds)[0].User != "tacitus" ||
		(*cmds)[0].Source != "api" {
		t.Errorf("tacitus api send code=%d cmds=%+v body=%v", code, *cmds, body)
	}
	if code, _ := doReq(t, s, "POST", "/send", "", `{"conversation":"x","text":"y"}`); code != 401 {
		t.Errorf("unauthed send = %d, want 401", code)
	}
}

func TestF33SentLedgerEndpoint(t *testing.T) {
	s, _ := f27Server(t)
	oz := ozToken(t, s)
	// oz queries oz: match
	code, body := doReq(t, s, "GET",
		"/sent-ledger?channel=%23tcpdirect&text=oz+said+this", oz, "")
	if code != 200 || body["match"] != true {
		t.Fatalf("oz ledger query code=%d body=%v", code, body)
	}
	// oz queries tacitus read-only (f31 shape): match
	code, body = doReq(t, s, "GET",
		"/sent-ledger?user=tacitus&channel=%23hardchats-test&text=tacitus+said+this", oz, "")
	if code != 200 || body["match"] != true {
		t.Fatalf("oz->tacitus ledger query code=%d body=%v", code, body)
	}
	// tacitus queries own: match; tacitus queries oz: refused
	code, body = doReq(t, s, "GET",
		"/sent-ledger?channel=%23hardchats-test&text=tacitus+said+this", "tacitus-tok", "")
	if code != 200 || body["match"] != true {
		t.Fatalf("tacitus ledger query code=%d body=%v", code, body)
	}
	if code, _ := doReq(t, s, "GET",
		"/sent-ledger?user=oz&channel=%23tcpdirect&text=oz+said+this", "tacitus-tok", ""); code != 403 {
		t.Errorf("tacitus->oz ledger query = %d, want 403", code)
	}
	// miss + window
	_, body = doReq(t, s, "GET",
		"/sent-ledger?channel=%23tcpdirect&text=never+said", oz, "")
	if body["match"] != false {
		t.Errorf("miss query body=%v", body)
	}
	_, body = doReq(t, s, "GET",
		"/sent-ledger?channel=%23tcpdirect&text=oz+said+this&since=2000", oz, "")
	if body["match"] != false {
		t.Errorf("window query body=%v", body)
	}
	if code, _ := doReq(t, s, "GET", "/sent-ledger?channel=%23tcpdirect", oz, ""); code != 400 {
		t.Errorf("missing text = %d, want 400", code)
	}
	var _ = http.StatusOK
}
