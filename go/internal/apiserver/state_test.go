package apiserver

// state store contract tests (STATE-STORE.md): auth, rev
// checking, validation surfacing, machine/mcp read-only,
// per-user isolation, read-only view, rate limit, ws fan-out
// + hello/resync state.

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/casuconsulto/bownser/go/internal/statestore"
)

const layoutDocJSON = `{"v":1,"type_order":["rooms","dms"],
"rooms":{"pinned":[{"kind":"entry","id":"irc:oz:ircd.chat:#tcpdirect"}],
"order":["g-projects","$rooms"],
"groups":{"g-projects":{"name":"projects","color":"mint","entries":["irc:oz:ircd.chat:#casuconsulto"]}},
"bucket":["irc:ircd.chat:#alpha"]},
"dms":{"pinned":[],"order":["$dms"],"groups":{},"bucket":["irc:oz:ircd.chat:sniff"]}}`

func stateServer(t *testing.T, mutate func(*Options)) (*Server, *httptest.Server) {
	t.Helper()
	opts := Options{
		PasscodeHash: hashOf("hunter2"),
		Secret:       "state-test-secret",
		MachineToken: "machine-tok",
		MCPToken:     "mcp-tok",
		UserTokens:   map[string]string{"tacitus": "tacitus-tok"},
		DefaultUser:  "oz", DefaultServer: "ircd.chat",
		AdminUsers: []string{"oz"}, MCPUser: "oz",
		KnownUsers: []string{"oz", "tacitus"},
		State:      fakeState{},
		StateStore: statestore.New(t.TempDir(), "oz"),
	}
	if mutate != nil {
		mutate(&opts)
	}
	s := New(opts)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return s, srv
}

func putLayout(t *testing.T, s *Server, token string, baseRev int, client string) (int, map[string]any) {
	t.Helper()
	body := `{"base_rev":` + itoa(int64(baseRev)) + `,"client":"` + client +
		`","doc":` + layoutDocJSON + `}`
	return doReq(t, s, "PUT", "/state/layout", token, body)
}

func TestStateLayoutAuthAndShape(t *testing.T) {
	s, _ := stateServer(t, nil)
	oz := ozToken(t, s)

	// unauthed = 401 before 404, on the route and off it
	for _, path := range []string{"/state/layout", "/state/nope"} {
		if code, _ := doReq(t, s, "GET", path, "", ""); code != 401 {
			t.Errorf("unauthed GET %s: %d, want 401", path, code)
		}
	}
	if code, _ := doReq(t, s, "PUT", "/state/layout", "", `{}`); code != 401 {
		t.Errorf("unauthed PUT: %d, want 401", code)
	}
	if code, _ := doReq(t, s, "GET", "/state/nope", oz, ""); code != 404 {
		t.Errorf("authed unknown state doc: %d, want 404", code)
	}

	// never written: rev 0, doc null
	code, body := doReq(t, s, "GET", "/state/layout", oz, "")
	if code != 200 || body["ok"] != true || body["rev"] != float64(0) || body["doc"] != nil {
		t.Fatalf("never-written GET: %d %v", code, body)
	}

	// first write creates rev 1; legacy ids normalized
	code, body = putLayout(t, s, oz, 0, "la.irc")
	if code != 200 || body["rev"] != float64(1) {
		t.Fatalf("first PUT: %d %v", code, body)
	}
	code, body = doReq(t, s, "GET", "/state/layout", oz, "")
	if code != 200 || body["rev"] != float64(1) {
		t.Fatalf("GET after PUT: %d %v", code, body)
	}
	docJSON, _ := json.Marshal(body["doc"])
	if !strings.Contains(string(docJSON), "irc:oz:ircd.chat:#alpha") ||
		strings.Contains(string(docJSON), `"irc:ircd.chat:#alpha"`) {
		t.Errorf("stored doc not normalized: %s", docJSON)
	}

	// stale base_rev: 409 with the server doc for re-render
	code, body = putLayout(t, s, oz, 0, "hardchats-web")
	if code != 409 || body["ok"] != false || body["rev"] != float64(1) || body["doc"] == nil {
		t.Fatalf("stale PUT: %d %v", code, body)
	}
	// future base_rev conflicts too
	if code, _ := putLayout(t, s, oz, 99, "la.irc"); code != 409 {
		t.Errorf("future base_rev PUT: %d, want 409", code)
	}
}

func TestStateLayoutValidationSurfacing(t *testing.T) {
	s, _ := stateServer(t, nil)
	oz := ozToken(t, s)
	put := func(body string) (int, map[string]any) {
		return doReq(t, s, "PUT", "/state/layout", oz, body)
	}
	dup := strings.Replace(layoutDocJSON, `"bucket":["irc:ircd.chat:#alpha"]`,
		`"bucket":["irc:oz:ircd.chat:#casuconsulto"]`, 1)
	code, body := put(`{"base_rev":0,"client":"la.irc","doc":` + dup + `}`)
	if code != 422 || !strings.Contains(body["error"].(string), "two homes") {
		t.Errorf("duplicate home: %d %v", code, body)
	}
	wrongType := strings.Replace(layoutDocJSON, `"bucket":["irc:ircd.chat:#alpha"]`,
		`"bucket":["irc:oz:ircd.chat:sniff"]`, 1)
	code, body = put(`{"base_rev":0,"client":"la.irc","doc":` + wrongType + `}`)
	if code != 422 || !strings.Contains(body["error"].(string), "cannot live in the rooms tree") {
		t.Errorf("wrong type: %d %v", code, body)
	}
	for name, bodyStr := range map[string]string{
		"missing base_rev": `{"client":"la.irc","doc":` + layoutDocJSON + `}`,
		"negative base":    `{"base_rev":-1,"client":"la.irc","doc":` + layoutDocJSON + `}`,
		"missing client":   `{"base_rev":0,"doc":` + layoutDocJSON + `}`,
		"null doc":         `{"base_rev":0,"client":"la.irc","doc":null}`,
	} {
		if code, _ := put(bodyStr); code != 422 {
			t.Errorf("%s: %d, want 422", name, code)
		}
	}
	if code, _ := put(`{not json`); code != 400 {
		t.Errorf("malformed json: %d, want 400", code)
	}
	// nothing landed through any of that
	if _, body := doReq(t, s, "GET", "/state/layout", oz, ""); body["rev"] != float64(0) {
		t.Errorf("rev moved on rejected writes: %v", body)
	}
}

func TestStateLayoutMachineMCPReadOnly(t *testing.T) {
	s, _ := stateServer(t, nil)
	oz := ozToken(t, s)
	if code, _ := putLayout(t, s, oz, 0, "la.irc"); code != 200 {
		t.Fatalf("seed PUT %d", code)
	}
	// machine + mcp read allowed
	for _, token := range []string{"machine-tok", "mcp-tok"} {
		code, body := doReq(t, s, "GET", "/state/layout", token, "")
		if code != 200 || body["rev"] != float64(1) {
			t.Errorf("read with %s: %d %v", token, code, body)
		}
		// write refused even at the right rev
		if code, _ := putLayout(t, s, token, 1, "mcp"); code != 403 {
			t.Errorf("write with %s: %d, want 403", token, code)
		}
	}
	// machine may name a user; unknown user 404s
	if code, body := doReq(t, s, "GET", "/state/layout?user=tacitus", "machine-tok", ""); code != 200 || body["rev"] != float64(0) {
		t.Errorf("machine ?user=tacitus: %d %v", code, body)
	}
	if code, _ := doReq(t, s, "GET", "/state/layout?user=nobody", "machine-tok", ""); code != 404 {
		t.Errorf("machine ?user=nobody: %d, want 404", code)
	}
}

func TestStateLayoutPerUserAndView(t *testing.T) {
	s, _ := stateServer(t, nil)
	oz := ozToken(t, s)
	if code, _ := putLayout(t, s, oz, 0, "la.irc"); code != 200 {
		t.Fatalf("oz PUT %d", code)
	}
	// tacitus has his own (empty) doc, writes his own rev line
	if _, body := doReq(t, s, "GET", "/state/layout", "tacitus-tok", ""); body["rev"] != float64(0) || body["doc"] != nil {
		t.Errorf("tacitus sees oz doc: %v", body)
	}
	if code, body := putLayout(t, s, "tacitus-tok", 0, "la.irc"); code != 200 || body["rev"] != float64(1) {
		t.Errorf("tacitus PUT: %d %v", code, body)
	}
	// read-only view: oz viewing tacitus renders oz's layout
	code, body := doReq(t, s, "GET", "/state/layout?user=tacitus", oz, "")
	if code != 200 || body["rev"] != float64(1) {
		t.Errorf("oz view GET: %d %v", code, body)
	}
	// writes naming another user are refused both ways
	bodyStr := `{"base_rev":1,"client":"la.irc","doc":` + layoutDocJSON + `}`
	if code, _ := doReq(t, s, "PUT", "/state/layout?user=tacitus", oz, bodyStr); code != 403 {
		t.Errorf("oz PUT ?user=tacitus: %d, want 403", code)
	}
	if code, _ := doReq(t, s, "PUT", "/state/layout?user=oz", "tacitus-tok", bodyStr); code != 403 {
		t.Errorf("tacitus PUT ?user=oz: %d, want 403", code)
	}
}

func TestStateLayoutWriteRateLimit(t *testing.T) {
	s, _ := stateServer(t, func(o *Options) { o.StateWriteLimitPerMinute = 3 })
	oz := ozToken(t, s)
	for rev := 0; rev < 3; rev++ {
		if code, _ := putLayout(t, s, oz, rev, "la.irc"); code != 200 {
			t.Fatalf("PUT rev %d: %d", rev, code)
		}
	}
	if code, _ := putLayout(t, s, oz, 3, "la.irc"); code != 429 {
		t.Errorf("4th PUT in a minute: %d, want 429", code)
	}
	// another user has their own bucket
	if code, _ := putLayout(t, s, "tacitus-tok", 0, "la.irc"); code != 200 {
		t.Errorf("tacitus PUT after oz capped: %d", code)
	}
}

func TestStateLayoutWSFanoutHelloResync(t *testing.T) {
	s, srv := stateServer(t, nil)
	oz := ozToken(t, s)

	ozWS, code := dialWS(t, srv.URL, "/ws",
		map[string]string{"Authorization": "Bearer " + oz})
	if code != 101 {
		t.Fatalf("oz ws dial %d", code)
	}
	defer ozWS.conn.Close()
	hello := ozWS.recvJSON(t)
	state, ok := hello["state"].(map[string]any)
	if !ok {
		t.Fatalf("hello has no state: %v", hello)
	}
	layout, ok := state["layout"].(map[string]any)
	if !ok || layout["rev"] != float64(0) || layout["doc"] != nil {
		t.Fatalf("hello state.layout: %v", state)
	}
	helloSeq := hello["seq"].(float64)

	tacWS, code := dialWS(t, srv.URL, "/ws",
		map[string]string{"Authorization": "Bearer tacitus-tok"})
	if code != 101 {
		t.Fatalf("tacitus ws dial %d", code)
	}
	defer tacWS.conn.Close()
	_ = tacWS.recvJSON(t) // hello

	// oz writes: fan-out to oz sockets only, client echoed
	if code, _ := putLayout(t, s, oz, 0, "la.irc"); code != 200 {
		t.Fatalf("oz PUT %d", code)
	}
	env := ozWS.recvJSON(t)
	if env["type"] != "state" || env["name"] != "layout" ||
		env["rev"] != float64(1) || env["client"] != "la.irc" ||
		env["doc"] == nil || env["seq"].(float64) <= helloSeq {
		t.Fatalf("state fan-out envelope: %v", env)
	}
	// tacitus writes next; the first frame he sees must be his
	// own write — oz's layout never crossed to his sockets
	// (admin mirror does not include state either).
	if code, _ := putLayout(t, s, "tacitus-tok", 0, "hardchats-web"); code != 200 {
		t.Fatalf("tacitus PUT %d", code)
	}
	env = tacWS.recvJSON(t)
	if env["type"] != "state" || env["client"] != "hardchats-web" || env["user"] != "tacitus" {
		t.Fatalf("tacitus first frame is not his own write: %v", env)
	}

	// send_state's pre-existing state:"queued" wire field
	// survives alongside hello/resync state:{layout:...}
	s.PublishSendStateFor("oz", "cid-1", "queued")
	env = ozWS.recvJSON(t)
	if env["type"] != "send_state" || env["state"] != "queued" {
		t.Fatalf("send_state envelope: %v", env)
	}

	// reconnect hello carries the current doc; a resume gap
	// resync carries it too
	ozWS2, code := dialWS(t, srv.URL, "/ws?last_seq=999999",
		map[string]string{"Authorization": "Bearer " + oz})
	if code != 101 {
		t.Fatalf("oz ws redial %d", code)
	}
	defer ozWS2.conn.Close()
	hello = ozWS2.recvJSON(t)
	layout = hello["state"].(map[string]any)["layout"].(map[string]any)
	if layout["rev"] != float64(1) || layout["doc"] == nil {
		t.Fatalf("reconnect hello layout: %v", layout)
	}
	resync := ozWS2.recvJSON(t)
	if resync["type"] != "resync" {
		t.Fatalf("expected resync, got %v", resync)
	}
	layout = resync["state"].(map[string]any)["layout"].(map[string]any)
	if layout["rev"] != float64(1) || layout["doc"] == nil {
		t.Fatalf("resync layout: %v", layout)
	}
}

func TestStateLayoutCORSPreflightPUT(t *testing.T) {
	s, _ := stateServer(t, nil)
	req := httptest.NewRequest("OPTIONS", "/state/layout", nil)
	req.Header.Set("Origin", "https://hardchats.casuconsulto.click")
	req.Header.Set("Access-Control-Request-Method", "PUT")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 204 ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), "PUT") {
		t.Errorf("preflight: %d methods=%q", rec.Code,
			rec.Header().Get("Access-Control-Allow-Methods"))
	}
}
