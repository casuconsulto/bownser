package daemon

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

// f21 daemon wiring: client-published commands route through the
// send queue; ws acks publish send_state instead of kv ack.
func TestPubsubCommandRoutesToSendQueue(t *testing.T) {
	d, api, _ := newTestDaemon(t)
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
	defer d.sendQueue.Stop()

	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "m1", Conversation: conv,
		Text: "hello\r\nPRIVMSG #evil :inject",
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "control", ClientID: "c1", Conversation: conv,
		Action: "topic", Text: "new topic",
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(lines)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	got := append([]string(nil), lines...)
	mu.Unlock()
	want := []string{
		"PRIVMSG #tcpdirect :hello",
		"PRIVMSG #tcpdirect :PRIVMSG #evil :inject", // sanitized: text, not command
		"TOPIC #tcpdirect :new topic",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines %q want %q", got, want)
	}
	// ws ids must not hit the kv ack path
	api.mu.Lock()
	acks := len(api.acks)
	api.mu.Unlock()
	if acks != 0 {
		t.Fatalf("kv ack called for ws message: %v", api.acks)
	}
	// echo published to ingest buffer as before
	found := false
	for _, e := range d.bufferEvents() {
		if e.Echo && e.Channel == "#tcpdirect" {
			found = true
		}
	}
	if !found {
		t.Fatal("echo event missing")
	}
}

func TestPubsubCommandValidation(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	for _, cmd := range []apiserver.Command{
		{Type: "message", ClientID: "x", Conversation: "irc:other.net:#tcpdirect", Text: "hi"},
		{Type: "message", ClientID: "x", Conversation: "messenger:123", Text: "hi"},
		{Type: "message", ClientID: "x", Conversation: "", Text: "hi"},
		{Type: "control", ClientID: "x", Conversation: "irc:" + d.cfg.IRCServer + ":#tcpdirect", Action: "explode"},
	} {
		if err := d.handlePubsubCommand(cmd); err == nil {
			t.Fatalf("expected error for %+v", cmd)
		}
	}
}

func TestPubsubSlashCommandsConsumed(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	d.opts.NowPlayingFetch = func() (map[string]any, error) {
		return map[string]any{"track": nil}, nil
	}
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "np1", Conversation: conv, Text: "/np",
	}); err != nil {
		t.Fatal(err)
	}
	// nothing playing -> silence; ack routed as send_state, not kv
	time.Sleep(100 * time.Millisecond)
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.acks) != 0 {
		t.Fatalf("kv ack for ws /np: %v", api.acks)
	}
	if d.sendQueue.PendingCount() != 0 {
		t.Fatal("/np text enqueued as chat")
	}
}
