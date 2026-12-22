package apiserver

// f34 slice 2 endpoint: POST /complete mode:"reply". context is
// server-side (recent ring first, archive history fallback) — the
// client sends no transcript, so it cannot fabricate one or pull
// another user's. same auth/opt-in/cross-user rules as inline.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/casuconsulto/bownser/go/internal/complete"
)

type replyPromptModel struct {
	reply string
	got   string
	calls int
}

func (m *replyPromptModel) Complete(ctx context.Context, user, prompt string) (string, error) {
	m.got = prompt
	m.calls++
	return m.reply, nil
}

type replyState struct {
	fakeUserState
	recent map[string][]map[string]any
}

func (s replyState) Recent(conversation string, limit int) (any, bool) {
	msgs, ok := s.recent[conversation]
	if !ok {
		return nil, false
	}
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return msgs, true
}

type replyArchive struct {
	rows  []string
	calls int
}

func (a *replyArchive) History(_ context.Context, conversation string, _ float64, _ bool, limit int) (Page, error) {
	a.calls++
	msgs := make([]json.RawMessage, 0, len(a.rows))
	for _, r := range a.rows {
		msgs = append(msgs, json.RawMessage(r))
	}
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return Page{Messages: msgs}, nil
}
func (a *replyArchive) Search(context.Context, SearchPredicate, string, float64, bool, int) (Page, error) {
	return Page{}, nil
}
func (a *replyArchive) Health(context.Context) (map[string]any, error) {
	return map[string]any{"ok": true}, nil
}

func f34ReplyServer(t *testing.T, state replyState, arc Archive) (*Server, *replyPromptModel, *complete.Service) {
	t.Helper()
	model := &replyPromptModel{reply: "yeah that makes sense to me"}
	svc, err := complete.NewService(complete.Options{
		Dir:   t.TempDir(),
		Model: model,
		Sources: map[string]complete.UserSources{
			"oz":      {Archives: []complete.ArchiveSource{{Dir: t.TempDir(), Nick: "oz"}}},
			"tacitus": {Archives: []complete.ArchiveSource{{Dir: t.TempDir(), Nick: "tacitus"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetCorpus("oz", []string{"yeah that makes sense to me honestly"})
	svc.SetCorpus("tacitus", []string{"yeah that makes sense to me honestly"})
	s := New(Options{
		PasscodeHash: hashOf("hunter2"),
		Secret:       "s3cret",
		MachineToken: "machine-tok",
		UserTokens:   map[string]string{"tacitus": "tacitus-tok"},
		DefaultUser:  "oz", DefaultServer: "ircd.chat",
		AdminUsers: []string{"oz"}, MCPUser: "oz",
		KnownUsers: []string{"oz", "tacitus"},
		State:      state,
		Archive:    arc,
		Complete:   svc,
	})
	return s, model, svc
}

var ozRecent = []map[string]any{
	{"type": "privmsg", "nick": "bob", "channel": "#tcpdirect", "text": "did the synth patch ever work"},
	{"type": "join", "nick": "carol", "channel": "#tcpdirect", "text": ""},
	{"type": "privmsg", "nick": "oz", "channel": "#tcpdirect", "text": "not yet, still fighting it", "echo": true},
	{"type": "privmsg", "nick": "bob", "channel": "#tcpdirect", "text": "what was wrong with it"},
	{"type": "privmsg", "nick": "mallory", "channel": "#tcpdirect", "text": "art art art", "is_art": true},
}

func TestCompleteReplyServerSideContext(t *testing.T) {
	state := replyState{recent: map[string][]map[string]any{
		"irc:oz:ircd.chat:#tcpdirect": ozRecent,
	}}
	s, model, svc := f34ReplyServer(t, state, nil)
	oz := ozSession(t, s)
	body := `{"conversation":"irc:oz:ircd.chat:#tcpdirect","prefix":"","mode":"reply"}`
	// default off: empty, model never called
	code, data := f34Req(t, s, "POST", "/complete", oz, body)
	if code != 200 || data["completion"] != "" || data["reason"] != "disabled" {
		t.Fatalf("default-off reply = %d %+v", code, data)
	}
	if model.calls != 0 {
		t.Fatal("model called while opted out")
	}
	_ = svc.SetEnabled("oz", true)
	code, data = f34Req(t, s, "POST", "/complete", oz, body)
	if code != 200 || data["ok"] != true || data["source"] != "model" ||
		data["completion"] != "yeah that makes sense to me" {
		t.Fatalf("reply = %d %+v", code, data)
	}
	for _, want := range []string{
		"bob: did the synth patch ever work",
		"you: not yet, still fighting it",
		"bob: what was wrong with it",
	} {
		if !strings.Contains(model.got, want) {
			t.Fatalf("prompt missing %q:\n%s", want, model.got)
		}
	}
	if strings.Contains(model.got, "art art art") {
		t.Fatalf("art row leaked into context:\n%s", model.got)
	}
}

func TestCompleteReplyArchiveFallback(t *testing.T) {
	// recent ring empty (fresh brain restart): archive history is
	// the authoritative fallback for the same conversation
	arc := &replyArchive{rows: []string{
		`{"type":"privmsg","nick":"bob","channel":"#tcpdirect","text":"archive question about the synth"}`,
		`{"type":"privmsg","nick":"oz","channel":"#tcpdirect","text":"archive answer from before","echo":true}`,
		`{"type":"privmsg","nick":"bob","channel":"#tcpdirect","text":"and what happened next"}`,
	}}
	state := replyState{recent: map[string][]map[string]any{
		"irc:oz:ircd.chat:#tcpdirect": {},
	}}
	s, model, svc := f34ReplyServer(t, state, arc)
	_ = svc.SetEnabled("oz", true)
	oz := ozSession(t, s)
	code, data := f34Req(t, s, "POST", "/complete", oz,
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","mode":"reply"}`)
	if code != 200 || data["source"] != "model" {
		t.Fatalf("archive-fallback reply = %d %+v", code, data)
	}
	if arc.calls == 0 || !strings.Contains(model.got, "archive question about the synth") {
		t.Fatalf("archive context not used, calls=%d prompt:\n%s", arc.calls, model.got)
	}
}

func TestCompleteReplyValidationAndScoping(t *testing.T) {
	state := replyState{recent: map[string][]map[string]any{
		"irc:oz:ircd.chat:#tcpdirect":           ozRecent,
		"irc:tacitus:ircd.chat:#hardchats-test": ozRecent,
	}}
	s, model, svc := f34ReplyServer(t, state, nil)
	_ = svc.SetEnabled("oz", true)
	_ = svc.SetEnabled("tacitus", true)
	oz := ozSession(t, s)

	// conversation required: server-side context needs one
	if code, _ := f34Req(t, s, "POST", "/complete", oz, `{"mode":"reply"}`); code != 400 {
		t.Fatalf("reply without conversation = %d, want 400", code)
	}
	// near-empty seed only: a real draft is inline mode's job
	if code, _ := f34Req(t, s, "POST", "/complete", oz,
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","mode":"reply","prefix":"`+
			strings.Repeat("word ", 20)+`"}`); code != 400 {
		t.Fatalf("reply with long prefix = %d, want 400", code)
	}
	// unknown mode still refused
	if code, _ := f34Req(t, s, "POST", "/complete", oz,
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","mode":"essay"}`); code != 400 {
		t.Fatalf("unknown mode = %d, want 400", code)
	}
	// cross-user: tacitus in oz's conversation, oz (admin, read-only
	// view exists) in tacitus's — reply is a write-side surface
	if code, _ := f34Req(t, s, "POST", "/complete", "tacitus-tok",
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","mode":"reply"}`); code != http.StatusForbidden {
		t.Fatalf("tacitus reply in oz conv = %d, want 403", code)
	}
	if code, _ := f34Req(t, s, "POST", "/complete", oz,
		`{"conversation":"irc:tacitus:ircd.chat:#hardchats-test","mode":"reply"}`); code != http.StatusForbidden {
		t.Fatalf("oz reply in tacitus conv = %d, want 403", code)
	}
	if code, _ := f34Req(t, s, "POST", "/complete", "machine-tok",
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","mode":"reply"}`); code != http.StatusForbidden {
		t.Fatalf("machine reply = %d, want 403", code)
	}
	if code, _ := f34Req(t, s, "POST", "/complete", "",
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","mode":"reply"}`); code != http.StatusUnauthorized {
		t.Fatalf("unauthed reply = %d, want 401", code)
	}
	// client-supplied transcript is ignored, never trusted
	code, data := f34Req(t, s, "POST", "/complete", oz,
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","mode":"reply",`+
			`"context":[{"nick":"eve","text":"fabricated context line"}]}`)
	if code != 200 || data["source"] != "model" {
		t.Fatalf("reply with client context field = %d %+v", code, data)
	}
	if strings.Contains(model.got, "fabricated context line") {
		t.Fatalf("client transcript reached the prompt:\n%s", model.got)
	}
}

func TestCompleteReplyNoContextIsEmptyNotError(t *testing.T) {
	state := replyState{recent: map[string][]map[string]any{}}
	s, model, svc := f34ReplyServer(t, state, nil)
	_ = svc.SetEnabled("oz", true)
	oz := ozSession(t, s)
	code, data := f34Req(t, s, "POST", "/complete", oz,
		`{"conversation":"irc:oz:ircd.chat:#nowhere","mode":"reply"}`)
	if code != 200 || data["completion"] != "" || data["source"] != "none" ||
		data["reason"] != "no_context" {
		t.Fatalf("no-context reply = %d %+v", code, data)
	}
	if model.calls != 0 {
		t.Fatal("model called with no context")
	}
}
