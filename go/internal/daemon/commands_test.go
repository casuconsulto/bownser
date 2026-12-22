package daemon

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/irc"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

// f32: fuller irc command set via control events + slash intercept.
// f24: recent ring, ui conversation list, dm publish.

func wireCapture(t *testing.T, d *Daemon) func() []string {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: func(line string) error {
			mu.Lock()
			lines = append(lines, line)
			mu.Unlock()
			return nil
		},
		Delay:  time.Millisecond,
		OnAck:  d.handleAck,
		OnEcho: d.handleOutboundEcho,
		Logf:   func(string, ...any) {},
	})
	d.sendQueue.Start()
	t.Cleanup(d.sendQueue.Stop)
	return func() []string {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(lines)
			mu.Unlock()
			_ = n
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			n2 := len(lines)
			mu.Unlock()
			if n2 == n && n2 > 0 {
				break
			}
		}
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func TestControlCommandSet(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	got := wireCapture(t, d)
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	cases := []struct{ action, text string }{
		{"op", "alice bob"},
		{"deop", "alice"},
		{"voice", "carol"},
		{"devoice", "carol"},
		{"kick", "mallory spamming hard"},
		{"ban", "mallory"},
		{"ban", "*!*@evil.example"},
		{"unban", "mallory"},
		{"mode", "+m"},
		{"topic", "new topic here"},
		{"invite", "dave"},
		{"invite", "dave #other"},
		{"whois", "alice"},
		{"nick", "oz2"},
		{"notice", "alice psst"},
		{"away", "brb lunch"},
		{"back", ""},
		{"quote", "PING :token123"},
		{"msg", "alice hi there"},
		{"me", "waves"},
	}
	for i, c := range cases {
		err := d.handlePubsubCommand(apiserver.Command{
			Type: "control", ClientID: "c" + itoa(i), Conversation: conv,
			Action: c.action, Text: c.text, User: "oz",
		})
		if err != nil {
			t.Fatalf("%s %q: %v", c.action, c.text, err)
		}
	}
	want := []string{
		"MODE #tcpdirect +oo alice bob",
		"MODE #tcpdirect -o alice",
		"MODE #tcpdirect +v carol",
		"MODE #tcpdirect -v carol",
		"KICK #tcpdirect mallory :spamming hard",
		"MODE #tcpdirect +b mallory!*@*",
		"MODE #tcpdirect +b *!*@evil.example",
		"MODE #tcpdirect -b mallory!*@*",
		"MODE #tcpdirect +m",
		"TOPIC #tcpdirect :new topic here",
		"INVITE dave #tcpdirect",
		"INVITE dave #other",
		"WHOIS alice",
		"NICK oz2",
		"NOTICE alice :psst",
		"AWAY :brb lunch",
		"AWAY",
		"PING :token123",
		"PRIVMSG alice :hi there",
		"PRIVMSG #tcpdirect :\x01ACTION waves\x01",
	}
	lines := got()
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines:\n%q\nwant:\n%q", lines, want)
	}
	// control raw lines never echo as chat rows
	for _, e := range d.bufferEvents() {
		if strings.Contains(e.Text, "MODE #tcpdirect") || strings.Contains(e.Text, "KICK") {
			t.Fatalf("control line echoed as chat: %+v", e)
		}
	}
}

func TestControlCommandValidation(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	bad := []struct{ action, text string }{
		{"op", ""},
		{"op", "bad nick!"},
		{"kick", "#channel"},
		{"ban", "a b"},
		{"mode", "m"},          // no +/-
		{"mode", "+m\r\nQUIT"}, // injection
		{"topic", "x\r\nQUIT"}, // injection
		{"nick", "bad nick"},
		{"whois", "a b"},
		{"invite", "#chan"},
		{"quote", "QUIT :bye"}, // daemon protection
		{"quote", "quit"},
		{"quote", "SQUIT server"},
		{"quote", "PING\r\nQUIT"},
		{"quote", ""},
		{"away", "x\r\nQUIT"},
		{"notice", "alice"}, // no text
		{"msg", "#chan hi"},
	}
	for _, c := range bad {
		err := d.handlePubsubCommand(apiserver.Command{
			Type: "control", ClientID: "bad", Conversation: conv,
			Action: c.action, Text: c.text, User: "oz",
		})
		if err == nil {
			t.Fatalf("%s %q: expected validation error", c.action, c.text)
		}
	}
}

func TestSlashInterceptCommands(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	got := wireCapture(t, d)
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	send := func(id, text string) {
		t.Helper()
		if err := d.handlePubsubCommand(apiserver.Command{
			Type: "message", ClientID: id, Conversation: conv, Text: text, User: "oz",
		}); err != nil {
			t.Fatal(err)
		}
	}
	send("s1", "/op alice")
	send("s2", "/whois bob")
	send("s3", "/away gone fishing")
	send("s4", "/back")
	send("s5", "/notice carol hey")
	send("s6", "/quote PING :x")
	send("s7", "/unknowncmd hello") // unknown slash stays chat
	send("s8", "//op alice")        // escaped slash is chat
	send("s9", ":np")               // tcpbot channel command stays chat
	lines := got()
	want := []string{
		"MODE #tcpdirect +o alice",
		"WHOIS bob",
		"AWAY :gone fishing",
		"AWAY",
		"NOTICE carol :hey",
		"PING :x",
		"PRIVMSG #tcpdirect :/unknowncmd hello",
		"PRIVMSG #tcpdirect :/op alice",
		"PRIVMSG #tcpdirect ::np",
	}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines:\n%q\nwant:\n%q", lines, want)
	}
}

func TestWhoisAndAwayNumericsSurfaceAsSystemRows(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	_ = wireCapture(t, d)
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "control", ClientID: "w1", Conversation: conv,
		Action: "whois", Text: "alice", User: "oz",
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "control", ClientID: "a1", Conversation: conv,
		Action: "away", Text: "brb", User: "oz",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	// numerics arrive as parsed events from the irc layer
	for _, line := range []string{
		":ircd.chat 311 test_bouncer alice aliceuser host.example * :Alice Liddell",
		":ircd.chat 319 test_bouncer alice :@#tcpdirect #other",
		":ircd.chat 301 test_bouncer alice :away msg here",
		":ircd.chat 318 test_bouncer alice :End of /WHOIS list",
		":ircd.chat 306 test_bouncer :You have been marked as being away",
	} {
		ev := irc.ParseLine(line)
		if ev == nil {
			t.Fatalf("numeric not parsed: %s", line)
		}
		d.HandleEvent(ev)
	}
	raw, found := d.Recent(conv, 100)
	if !found {
		t.Fatal("recent not found")
	}
	msgs := raw.([]*irc.Event)
	var texts []string
	for _, m := range msgs {
		if m.Type == "system" {
			texts = append(texts, m.Text)
		}
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"alice", "Alice Liddell", "#tcpdirect", "away msg here", "marked as being away"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("system rows missing %q:\n%s", want, joined)
		}
	}
	// numerics never reach ingest buffer / archive path
	for _, e := range d.bufferEvents() {
		if e.Type == "numeric" {
			t.Fatalf("numeric leaked to ingest: %+v", e)
		}
	}
}

func TestRecentRingAndDMConversation(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	// inbound dm: channel empty, conversation is the sender
	d.HandleEvent(&irc.Event{ID: "dm1", TS: 100, Type: "privmsg", Nick: "alice", Target: "test_bouncer", Text: "hi oz"})
	d.HandleEvent(ev("c1", 101, "privmsg", "#tcpdirect", "bob", "hello"))
	convDM := "irc:" + d.cfg.IRCServer + ":alice"
	raw, found := d.Recent(convDM, 10)
	msgs, _ := raw.([]*irc.Event)
	if !found || len(msgs) != 1 || msgs[0].Text != "hi oz" {
		t.Fatalf("dm recent = %v found=%v", msgs, found)
	}
	// dm appears in conversations as a ui conversation
	var dm *apiserver.Conversation
	convs := d.Conversations()
	for i := range convs {
		if convs[i].Channel == "alice" {
			dm = &convs[i]
		}
	}
	if dm == nil || !dm.DM || !dm.UI {
		t.Fatalf("dm conversation missing/not ui: %+v", convs)
	}
	// unknown conversation recent = not found; known-but-empty = found
	if _, found := d.Recent("irc:"+d.cfg.IRCServer+":#nope", 10); found {
		t.Fatal("unknown conversation reported found")
	}
}

func TestUIConversationJoinPartClose(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	_ = wireCapture(t, d)
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	ctl := func(id, conversation, action, text string) {
		t.Helper()
		if err := d.handlePubsubCommand(apiserver.Command{
			Type: "control", ClientID: id, Conversation: conversation,
			Action: action, Text: text, User: "oz",
		}); err != nil {
			t.Fatal(err)
		}
	}
	ctl("j1", "irc:"+d.cfg.IRCServer+":#newchan", "join", "")
	time.Sleep(50 * time.Millisecond)
	if !uiConvListed(d, "#newchan") {
		t.Fatal("join did not add ui conversation")
	}
	ctl("p1", "irc:"+d.cfg.IRCServer+":#newchan", "part", "")
	time.Sleep(50 * time.Millisecond)
	if uiConvListed(d, "#newchan") {
		t.Fatal("part did not remove ui conversation")
	}
	// dm open via msg control, close removes, no irc traffic for close
	ctl("m1", conv, "msg", "dave hello")
	time.Sleep(50 * time.Millisecond)
	if !uiConvListed(d, "dave") {
		t.Fatal("msg did not add dm ui conversation")
	}
	ctl("x1", "irc:"+d.cfg.IRCServer+":dave", "close", "")
	time.Sleep(50 * time.Millisecond)
	if uiConvListed(d, "dave") {
		t.Fatal("close did not remove dm ui conversation")
	}
	// persistence: a fresh daemon on the same log dir keeps the list
	d2 := New(Options{Config: d.cfg, API: newFakeAPI(), OutboxAPI: newFakeAPI(),
		Logf: func(string, ...any) {}})
	if !uiConvListed(d2, "#tcpdirect") {
		t.Fatal("seeded #tcpdirect missing after reload")
	}
}

func uiConvListed(d *Daemon, channel string) bool {
	for _, c := range d.Conversations() {
		if c.Channel == channel && c.UI {
			return true
		}
	}
	return false
}

func TestServiceNoticeNotDMConversation(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	d.HandleEvent(&irc.Event{ID: "n1", TS: 100, Type: "notice", Nick: "GLOBAL", Target: "test_bouncer", Text: "server notice"})
	if uiConvListed(d, "GLOBAL") {
		t.Fatal("service notice became a ui conversation")
	}
	if _, found := d.Recent("irc:"+d.cfg.IRCServer+":GLOBAL", 10); found {
		t.Fatal("service notice in recent ring")
	}
}

func TestOutboxErrorBackoff(t *testing.T) {
	d, _, outboxAPI := newTestDaemon(t)
	outboxAPI.outboxErr = true
	d.connectedFn = func() bool { return true }
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // sleep must abort on ctx, value still reported
	got := d.outboxCycle(ctx, 0.3, 0.3)
	if got < 2.5 {
		t.Fatalf("error backoff = %v, want >= 2.5", got)
	}
	got = d.outboxCycle(ctx, 0.3, got)
	if got < 5 {
		t.Fatalf("second error backoff = %v, want >= 5 (doubling)", got)
	}
}
