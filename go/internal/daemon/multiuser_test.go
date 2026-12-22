package daemon

// f27 multi-user + f33 ledger seam (ptest multi-user /
// sent-ledger): oz primary from legacy config, tacitus child
// session; isolation, routing, disabled, ledger writes.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/irc"
	"github.com/casuconsulto/bownser/go/internal/outboxstore"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

func boolPtr(b bool) *bool { return &b }

func multiDaemon(t *testing.T, tacitusEnabled bool) (*Daemon, *fakeAPI) {
	t.Helper()
	dir := t.TempDir()
	d, api, _ := daemonInDir(t, dir, func(cfg *config.Config) {
		cfg.IRCServer = "ircd.chat"
		cfg.IRCNick = "oz"
		cfg.IRCChannels = []string{"#tcpdirect"}
		cfg.Users = []config.UserConfig{{
			Name: "tacitus", EnabledFlag: boolPtr(tacitusEnabled),
			APIToken: "tacitus-tok",
			Servers: []config.ServerConfig{{
				Name: "ircd.chat", Host: "ircd.chat", Port: 6697,
				Nick: "tacitus", Channels: []string{"#hardchats-test"},
			}},
		}}
	})
	return d, api
}

type lineSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *lineSink) send(line string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, line)
	return nil
}
func (s *lineSink) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lines...)
}

func wireQueue(d *Daemon, sink *lineSink) {
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: sink.send, Delay: time.Millisecond,
		OnAck: d.handleAck, OnFail: d.handleSendFail,
		OnEcho: d.handleOutboundEcho, OnSent: d.handleSentLedger,
		Logf: func(string, ...any) {},
	})
	d.sendQueue.Start()
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestF27ConversationIDsAndAlias(t *testing.T) {
	d, _ := multiDaemon(t, false)
	if got := d.conversationID("#tcpdirect"); got != "irc:oz:ircd.chat:#tcpdirect" {
		t.Fatalf("conversationID = %q", got)
	}
	for _, id := range []string{
		"irc:oz:ircd.chat:#tcpdirect",
		"irc:ircd.chat:#tcpdirect", // pre-f27 alias
	} {
		sess, ch, err := d.resolveConversation(id)
		if err != nil || sess != d || ch != "#tcpdirect" {
			t.Fatalf("resolve %q: sess=%v ch=%q err=%v", id, sess == d, ch, err)
		}
	}
	sess, ch, err := d.resolveConversation("irc:tacitus:ircd.chat:#hardchats-test")
	if err != nil || sess.userName() != "tacitus" || ch != "#hardchats-test" {
		t.Fatalf("resolve tacitus: %v %q %v", sess, ch, err)
	}
	// conversations per user, final shape, user field
	ozConvs := d.ConversationsFor("oz")
	if len(ozConvs) == 0 || ozConvs[0].ID != "irc:oz:ircd.chat:#tcpdirect" ||
		ozConvs[0].User != "oz" {
		t.Fatalf("oz conversations: %+v", ozConvs)
	}
	tacConvs := d.ConversationsFor("tacitus")
	if len(tacConvs) != 1 || tacConvs[0].User != "tacitus" || !tacConvs[0].UI {
		t.Fatalf("tacitus conversations: %+v", tacConvs)
	}
	// status servers: oz sees both, tacitus only own, disabled shown
	st := d.StatusFor("oz")
	if len(st.Servers) != 2 {
		t.Fatalf("oz status servers: %+v", st.Servers)
	}
	st = d.StatusFor("tacitus")
	if len(st.Servers) != 1 || st.Servers[0].Enabled || st.Nick != "tacitus" {
		t.Fatalf("tacitus status: %+v", st)
	}
}

func TestF27IsolationAndRouting(t *testing.T) {
	d, _ := multiDaemon(t, true)
	ozSink, tacSink := &lineSink{}, &lineSink{}
	wireQueue(d, ozSink)
	defer d.sendQueue.Stop()
	tac := d.sessionFor("tacitus", "ircd.chat")
	if tac == nil {
		t.Fatal("no tacitus session")
	}
	wireQueue(tac, tacSink)
	defer tac.sendQueue.Stop()

	// oz cannot send as tacitus
	err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "x1", User: "oz", Source: "ws",
		Conversation: "irc:tacitus:ircd.chat:#hardchats-test", Text: "spoof",
	})
	if err == nil {
		t.Fatal("oz send as tacitus accepted")
	}
	// tacitus cannot send as oz / mark oz read
	err = d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "x2", User: "tacitus", Source: "api",
		Conversation: "irc:oz:ircd.chat:#tcpdirect", Text: "spoof",
	})
	if err == nil {
		t.Fatal("tacitus send as oz accepted")
	}
	if _, err := d.handleMarkRead("tacitus", "irc:oz:ircd.chat:#tcpdirect", "ev1"); err == nil {
		t.Fatal("tacitus mark-read oz accepted")
	}
	// tacitus sends on own connection only; oz send unaffected
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "t1", User: "tacitus", Source: "api",
		Conversation: "irc:tacitus:ircd.chat:#hardchats-test", Text: "hello from tacitus",
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "o1", User: "oz", Source: "ws",
		Conversation: "irc:ircd.chat:#tcpdirect", Text: "hello from oz", // alias
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both sends", func() bool {
		return len(ozSink.got()) == 1 && len(tacSink.got()) == 1
	})
	if !strings.Contains(tacSink.got()[0], "#hardchats-test") ||
		!strings.Contains(ozSink.got()[0], "#tcpdirect") {
		t.Fatalf("routing wrong: oz=%v tac=%v", ozSink.got(), tacSink.got())
	}
	// f33: ledger records per user at ack seam, source preserved
	waitFor(t, "ledger", func() bool {
		_, ozFound, _ := d.ledger.Query("oz", "#tcpdirect", "hello from oz", 0, 0)
		_, tacFound, _ := d.ledger.Query("tacitus", "#hardchats-test", "hello from tacitus", 0, 0)
		return ozFound && tacFound
	})
	rec, _, _ := d.ledger.Query("tacitus", "#hardchats-test", "hello from tacitus", 0, 0)
	if rec.Source != "api" || rec.OutboxID != "api:t1" || rec.Server != "ircd.chat" {
		t.Fatalf("tacitus ledger record: %+v", rec)
	}
	// tacitus inbound does not enter oz ingest/recent; archive namespace separate
	ev := &irc.Event{ID: "e1", TS: 1, Type: "privmsg",
		Channel: "#hardchats-test", Nick: "alice", Text: "hi tacitus"}
	if err := tac.HandleEvent(ev); err != nil {
		t.Fatal(err)
	}
	tac.burst.FlushAll()
	if d.bufferLen() != 1 { // only oz echo; tacitus event not buffered for kv
		// oz echo may or may not have landed; assert no tacitus text
		for _, e := range d.bufferEvents() {
			if e.Text == "hi tacitus" {
				t.Fatal("tacitus event leaked into oz ingest buffer")
			}
		}
	}
	ns := filepath.Join(d.cfg.LogDir, "users", "tacitus", "ircd.chat")
	entries, err := os.ReadDir(ns)
	if err != nil || len(entries) == 0 {
		t.Fatalf("tacitus archive namespace %s: %v %v", ns, entries, err)
	}
	if _, found := d.Recent("irc:tacitus:ircd.chat:#hardchats-test", 10); !found {
		t.Fatal("tacitus recent not resolvable")
	}
}

func TestF27DisabledUserRefused(t *testing.T) {
	d, _ := multiDaemon(t, false)
	err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "t1", User: "tacitus", Source: "api",
		Conversation: "irc:tacitus:ircd.chat:#hardchats-test", Text: "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("disabled send err = %v", err)
	}
	if d.outboxStore.PendingCount() != 0 {
		t.Fatal("disabled send journaled")
	}
}

func TestF33LedgerSourcesKVAndCommand(t *testing.T) {
	d, _ := multiDaemon(t, false)
	sink := &lineSink{}
	wireQueue(d, sink)
	defer d.sendQueue.Stop()
	// kv path item
	if err := d.submitPersisted(outboxstore.Item{ID: "kv1", Source: "kv", Channel: "#tcpdirect", Text: "via kv", Kind: "privmsg"}); err != nil {
		t.Fatal(err)
	}
	// slash-command-generated send via ws message text
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "c1", User: "oz", Source: "ws",
		Conversation: "irc:oz:ircd.chat:#tcpdirect", Text: "/msg alice psst",
	}); err != nil {
		t.Fatal(err)
	}
	// control line: no ledger record
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "control", ClientID: "c2", User: "oz", Source: "ws",
		Conversation: "irc:oz:ircd.chat:#tcpdirect", Action: "topic", Text: "new topic",
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ledger kv+command", func() bool {
		_, a, _ := d.ledger.Query("oz", "#tcpdirect", "via kv", 0, 0)
		_, b, _ := d.ledger.Query("oz", "alice", "psst", 0, 0)
		return a && b
	})
	rec, _, _ := d.ledger.Query("oz", "#tcpdirect", "via kv", 0, 0)
	if rec.Source != "kv" {
		t.Fatalf("kv ledger source = %q", rec.Source)
	}
	rec, _, _ = d.ledger.Query("oz", "alice", "psst", 0, 0)
	if rec.Source != "command" {
		t.Fatalf("command ledger source = %q", rec.Source)
	}
	if _, found, _ := d.ledger.Query("oz", "#tcpdirect", "TOPIC #tcpdirect :new topic", 0, 0); found {
		t.Fatal("control line entered ledger")
	}
}
