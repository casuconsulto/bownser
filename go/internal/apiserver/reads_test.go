package apiserver

// f23 granular read endpoints, translated from
// go/tests/spec/granular-reads.ptest.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

type fakeReadState struct{ fakeState }

func (fakeReadState) Users(conversation string) ([]User, bool) {
	switch conversation {
	case "irc:irc.example:#tcpdirect":
		return []User{
			{Nick: "sniff", Modes: "o", Prefix: "@"},
			{Nick: "alice", Modes: "v", Prefix: "+"},
			{Nick: "bob", Modes: "", Prefix: ""},
		}, true
	case "irc:irc.example:alice":
		return []User{{Nick: "alice"}}, true
	}
	return nil, false
}

type fakeArchive struct {
	historyCalls int
	searchCalls  int
	healthErr    error
	err          error
	lastConv     string
	lastLimit    int
	lastBefore   float64
	lastHas      bool
	lastQ        string
	lastPred     SearchPredicate
}

func pageOf(ts ...float64) Page {
	msgs := []json.RawMessage{}
	for i, t := range ts {
		msgs = append(msgs, json.RawMessage(
			fmt.Sprintf(`{"id":"m%d","ts":%v,"channel":"#tcpdirect","nick":"alice","text":"banana %d"}`, i, t, i)))
	}
	return Page{Messages: msgs, HasMore: true}
}

func (f *fakeArchive) History(_ context.Context, conversation string, beforeTS float64, hasBefore bool, limit int) (Page, error) {
	f.historyCalls++
	f.lastConv, f.lastBefore, f.lastHas, f.lastLimit = conversation, beforeTS, hasBefore, limit
	if f.err != nil {
		return Page{}, f.err
	}
	if conversation == "irc:other.example:#tcpdirect" {
		return Page{}, ErrUnknownConversation
	}
	return pageOf(100, 200), nil
}

func (f *fakeArchive) Search(_ context.Context, pred SearchPredicate, conversation string, beforeTS float64, hasBefore bool, limit int) (Page, error) {
	q := pred.Q
	f.searchCalls++
	f.lastQ, f.lastPred, f.lastConv, f.lastBefore, f.lastHas, f.lastLimit = q, pred, conversation, beforeTS, hasBefore, limit
	if f.err != nil {
		return Page{}, f.err
	}
	return pageOf(300, 250), nil // newest first
}

func (f *fakeArchive) Health(_ context.Context) (map[string]any, error) {
	if f.healthErr != nil {
		return nil, f.healthErr
	}
	return map[string]any{"count": 42, "oldest_ts": 1.0, "newest_ts": 300.0, "fts5": true}, nil
}

func readServer(t *testing.T, arc Archive) (string, string) {
	t.Helper()
	srv := testServer(t, func(o *Options) {
		o.State = fakeReadState{}
		o.Archive = arc
	})
	return srv.URL, authToken(t, srv.URL)
}

func decode(t *testing.T, r *http.Response) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return body
}

func TestChannelsExcludesDMs(t *testing.T) {
	base, tok := readServer(t, &fakeArchive{})
	if r := get(t, base+"/channels", ""); r.StatusCode != 401 {
		t.Fatalf("unauthed channels: %d", r.StatusCode)
	}
	body := decode(t, get(t, base+"/channels", tok))
	chans, _ := body["channels"].([]any)
	if len(chans) != 1 {
		t.Fatalf("channels %v", body)
	}
	first, _ := chans[0].(map[string]any)
	if first["channel"] != "#tcpdirect" || first["id"] != "irc:irc.example:#tcpdirect" {
		t.Fatalf("channel row %v", first)
	}
}

func TestUsersSnapshotOnRequest(t *testing.T) {
	base, tok := readServer(t, &fakeArchive{})
	conv := url.QueryEscape("irc:irc.example:#tcpdirect")
	if r := get(t, base+"/users?conversation="+conv, ""); r.StatusCode != 401 {
		t.Fatalf("unauthed users: %d", r.StatusCode)
	}
	body := decode(t, get(t, base+"/users?conversation="+conv, tok))
	users, _ := body["users"].([]any)
	if len(users) != 3 || body["count"] != float64(3) ||
		body["conversation"] != "irc:irc.example:#tcpdirect" {
		t.Fatalf("users body %v", body)
	}
	op, _ := users[0].(map[string]any)
	if op["nick"] != "sniff" || op["modes"] != "o" || op["prefix"] != "@" {
		t.Fatalf("op row %v", op)
	}
	// dm peer row
	body = decode(t, get(t, base+"/users?conversation="+url.QueryEscape("irc:irc.example:alice"), tok))
	if users, _ := body["users"].([]any); len(users) != 1 {
		t.Fatalf("dm users %v", body)
	}
	if r := get(t, base+"/users?conversation="+url.QueryEscape("irc:irc.example:#nope"), tok); r.StatusCode != 404 {
		t.Fatalf("unknown conversation: %d", r.StatusCode)
	}
	if r := get(t, base+"/users", tok); r.StatusCode != 400 {
		t.Fatalf("missing conversation: %d", r.StatusCode)
	}
}

func TestHistoryPagedAndValidated(t *testing.T) {
	arc := &fakeArchive{}
	base, tok := readServer(t, arc)
	conv := url.QueryEscape("irc:irc.example:#tcpdirect")
	if r := get(t, base+"/history?conversation="+conv, ""); r.StatusCode != 401 {
		t.Fatalf("unauthed history: %d", r.StatusCode)
	}
	if arc.historyCalls != 0 {
		t.Fatal("archive called for unauthed request")
	}
	body := decode(t, get(t, base+"/history?conversation="+conv+"&limit=2", tok))
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 2 || body["has_more"] != true || body["limit"] != float64(2) ||
		body["next_before_ts"] != float64(100) { // oldest of ascending page
		t.Fatalf("history body %v", body)
	}
	if arc.lastConv != "irc:irc.example:#tcpdirect" || arc.lastHas {
		t.Fatalf("archive args conv=%q hasBefore=%v", arc.lastConv, arc.lastHas)
	}
	// cursor + clamp
	body = decode(t, get(t, base+"/history?conversation="+conv+"&before_ts=100&limit=9999", tok))
	if body["limit"] != float64(200) || arc.lastLimit != 200 ||
		!arc.lastHas || arc.lastBefore != 100 {
		t.Fatalf("clamp/cursor body=%v arc=%+v", body, arc)
	}
	for _, bad := range []string{
		"/history", // missing conversation
		"/history?conversation=" + conv + "&limit=0",
		"/history?conversation=" + conv + "&limit=abc",
		"/history?conversation=" + conv + "&before_ts=-1",
		"/history?conversation=" + conv + "&before_ts=xyz",
	} {
		if r := get(t, base+bad, tok); r.StatusCode != 400 {
			t.Fatalf("%s: %d, want 400", bad, r.StatusCode)
		}
	}
	if r := get(t, base+"/history?conversation="+url.QueryEscape("irc:other.example:#tcpdirect"), tok); r.StatusCode != 404 {
		t.Fatalf("wrong server namespace: %d", r.StatusCode)
	}
}

func TestSearchPagedAndValidated(t *testing.T) {
	arc := &fakeArchive{}
	base, tok := readServer(t, arc)
	if r := get(t, base+"/search?q=banana", ""); r.StatusCode != 401 {
		t.Fatalf("unauthed search: %d", r.StatusCode)
	}
	if arc.searchCalls != 0 {
		t.Fatal("archive called for unauthed search")
	}
	conv := url.QueryEscape("irc:irc.example:#tcpdirect")
	body := decode(t, get(t, base+"/search?q=banana&conversation="+conv+"&limit=9999", tok))
	results, _ := body["results"].([]any)
	if len(results) != 2 || body["limit"] != float64(100) ||
		body["next_before_ts"] != float64(250) { // oldest of newest-first page
		t.Fatalf("search body %v", body)
	}
	if arc.lastQ != "banana" || arc.lastConv != "irc:irc.example:#tcpdirect" {
		t.Fatalf("archive args %+v", arc)
	}
	for _, bad := range []string{"/search", "/search?q=%20%20", "/search?q=banana&limit=-3"} {
		if r := get(t, base+bad, tok); r.StatusCode != 400 {
			t.Fatalf("%s: %d, want 400", bad, r.StatusCode)
		}
	}
}

func TestArchiveUnavailable503(t *testing.T) {
	// unconfigured
	base, tok := readServer(t, nil)
	conv := url.QueryEscape("irc:irc.example:#tcpdirect")
	if r := get(t, base+"/history?conversation="+conv, tok); r.StatusCode != 503 {
		t.Fatalf("unconfigured history: %d", r.StatusCode)
	}
	if r := get(t, base+"/search?q=banana", tok); r.StatusCode != 503 {
		t.Fatalf("unconfigured search: %d", r.StatusCode)
	}
	body := decode(t, get(t, base+"/health", tok))
	arch, _ := body["archive"].(map[string]any)
	if body["ok"] != true || arch["configured"] != false {
		t.Fatalf("health unconfigured %v", body)
	}
	// configured but down
	arc := &fakeArchive{err: errors.New("dial refused token=secret"), healthErr: errors.New("down")}
	base, tok = readServer(t, arc)
	r := get(t, base+"/history?conversation="+conv, tok)
	if r.StatusCode != 503 {
		t.Fatalf("down history: %d", r.StatusCode)
	}
	body = decode(t, r)
	if body["error"] != "archive unavailable" {
		t.Fatalf("error leak/shape %v", body)
	}
	body = decode(t, get(t, base+"/health", tok))
	arch, _ = body["archive"].(map[string]any)
	if body["ok"] != true || arch["configured"] != true || arch["ok"] != false {
		t.Fatalf("health archive-down %v", body)
	}
}

func TestStatusHealthEnriched(t *testing.T) {
	base, tok := readServer(t, &fakeArchive{})
	body := decode(t, get(t, base+"/status", tok))
	if body["version"] != "test" || body["archive_configured"] != true {
		t.Fatalf("status %v", body)
	}
	if _, ok := body["uptime_sec"]; !ok {
		t.Fatalf("status missing uptime_sec %v", body)
	}
	body = decode(t, get(t, base+"/health", tok))
	arch, _ := body["archive"].(map[string]any)
	if body["ok"] != true || body["connected"] != true || body["version"] != "test" ||
		arch["configured"] != true || arch["count"] != float64(42) {
		t.Fatalf("health %v", body)
	}
	if r := get(t, base+"/health", ""); r.StatusCode != 401 {
		t.Fatalf("unauthed health: %d", r.StatusCode)
	}
}
