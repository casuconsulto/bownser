// f22 daemon wiring, translated from
// tests/spec/persistent-outbox.ptest: persist before send,
// restart replay, ack ordering, dedupe, overflow refusal,
// mark-read persistence, wire-failure retry, kv regression.
package daemon

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiclient"
	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

func daemonInDir(t *testing.T, dir string, tweak func(*config.Config)) (*Daemon, *fakeAPI, *fakeAPI) {
	t.Helper()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	cfg := testConfig(dir)
	if tweak != nil {
		tweak(&cfg)
	}
	d := New(Options{
		Config: cfg, API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
	})
	if d.outboxStore == nil {
		t.Fatal("outbox journal not opened")
	}
	return d, api, outboxAPI
}

func fakeSendQueue(d *Daemon, send func(string) error) {
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: send, Delay: time.Millisecond,
		OnAck: d.handleAck, OnFail: d.handleSendFail,
		OnEcho: d.handleOutboundEcho,
		Logf:   func(string, ...any) {},
	})
}

func TestWSPublishPersistedAndReplayedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	d1, _, _ := daemonInDir(t, dir, nil)
	conv := "irc:" + d1.cfg.IRCServer + ":#tcpdirect"
	// send queue never started: item journaled + dispatched to a
	// queue that never drains = daemon killed mid-flight
	for _, m := range []struct{ id, text string }{
		{"m1", "first"}, {"m2", "second"},
	} {
		if err := d1.handlePubsubCommand(apiserver.Command{
			Type: "message", ClientID: m.id, Conversation: conv, Text: m.text,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := d1.outboxStore.PendingCount(); got != 2 {
		t.Fatalf("pending before kill = %d", got)
	}
	d1.outboxStore.Close() // process death; journal already fsynced

	d2, api2, _ := daemonInDir(t, dir, nil)
	fake := &fakeIRC{}
	fakeSendQueue(d2, fake.send)
	d2.sendQueue.Start()
	defer d2.sendQueue.Stop()
	d2.replayPending()

	waitUntil(t, "replayed sends", func() bool { return len(fake.all()) == 2 })
	lines := fake.all()
	if lines[0] != "PRIVMSG #tcpdirect :first" ||
		lines[1] != "PRIVMSG #tcpdirect :second" {
		t.Fatalf("replay order = %q", lines)
	}
	waitUntil(t, "journal drained", func() bool {
		return d2.outboxStore.PendingCount() == 0
	})
	api2.mu.Lock()
	defer api2.mu.Unlock()
	if len(api2.acks) != 0 {
		t.Fatalf("ws replay hit kv ack: %v", api2.acks)
	}
}

func TestClientIDDedupePendingAndAcked(t *testing.T) {
	d, _, _ := daemonInDir(t, t.TempDir(), nil)
	fake := &fakeIRC{}
	fakeSendQueue(d, fake.send)
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	cmd := apiserver.Command{Type: "message", ClientID: "dup1",
		Conversation: conv, Text: "once"}
	if err := d.handlePubsubCommand(cmd); err != nil {
		t.Fatal(err)
	}
	if err := d.handlePubsubCommand(cmd); err != nil {
		t.Fatal(err)
	}
	if got := d.outboxStore.PendingCount(); got != 1 {
		t.Fatalf("pending after dup publish = %d", got)
	}
	d.sendQueue.Start()
	defer d.sendQueue.Stop()
	waitUntil(t, "one send", func() bool { return len(fake.all()) == 1 })
	waitUntil(t, "acked", func() bool { return d.outboxStore.PendingCount() == 0 })
	// republish after sent: idempotent, no resend
	if err := d.handlePubsubCommand(cmd); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if len(fake.all()) != 1 {
		t.Fatalf("acked client_id resent: %q", fake.all())
	}
}

func TestKVItemJournaledAckedAndTombstoneRedelivery(t *testing.T) {
	d, api, outboxAPI := daemonInDir(t, t.TempDir(), nil)
	fake := &fakeIRC{}
	fakeSendQueue(d, fake.send)
	d.sendQueue.Start()
	defer d.sendQueue.Stop()
	d.connectedFn = func() bool { return true }
	item := apiclient.OutboxItem{ID: "kv-1", Channel: "#c", Text: "hi", Kind: "privmsg"}
	outboxAPI.outbox = []apiclient.OutboxItem{item}

	// kv ack fails after wire send + journal ack
	api.mu.Lock()
	api.ackOK = false
	api.mu.Unlock()
	d.outboxCycle(context.Background(), 0.05, 0.05)
	waitUntil(t, "sent", func() bool { return len(fake.all()) == 1 })
	waitUntil(t, "journal acked + kv ack attempted", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return d.outboxStore.PendingCount() == 0 && len(api.acks) >= 1
	})
	// kv redelivers (its ack failed): tombstone dedupes, kv ack
	// retried, no resend
	api.mu.Lock()
	api.ackOK = true
	api.mu.Unlock()
	d.outboxCycle(context.Background(), 0.05, 0.05)
	time.Sleep(50 * time.Millisecond)
	if len(fake.all()) != 1 {
		t.Fatalf("kv redelivery resent: %q", fake.all())
	}
	api.mu.Lock()
	acks := len(api.acks)
	api.mu.Unlock()
	if acks < 2 {
		t.Fatalf("kv ack not retried on redelivery: %d", acks)
	}
}

func TestWireFailureStaysPendingAndRetries(t *testing.T) {
	d, _, _ := daemonInDir(t, t.TempDir(), nil)
	var mu sync.Mutex
	fail := true
	var lines []string
	fakeSendQueue(d, func(line string) error {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return errors.New("socket down")
		}
		lines = append(lines, line)
		return nil
	})
	d.sendQueue.Start()
	defer d.sendQueue.Stop()
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "r1", Conversation: conv, Text: "retry me",
	}); err != nil {
		t.Fatal(err)
	}
	// failed send clears dispatched, item stays journaled
	waitUntil(t, "dispatched cleared", func() bool {
		d.inFlightMu.Lock()
		defer d.inFlightMu.Unlock()
		return !d.inFlight["ws:r1"]
	})
	if got := d.outboxStore.PendingCount(); got != 1 {
		t.Fatalf("pending after wire failure = %d", got)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	d.connectedFn = func() bool { return true }
	for _, item := range d.outboxStore.Pending() {
		d.dispatch(item) // what retryLoop does on its tick
	}
	waitUntil(t, "retry sent", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(lines) == 1
	})
	waitUntil(t, "acked after retry", func() bool {
		return d.outboxStore.PendingCount() == 0
	})
}

func TestOverflowRefusesWSPublish(t *testing.T) {
	d, _, _ := daemonInDir(t, t.TempDir(), func(c *config.Config) {
		c.OutboxMaxPending = 1
	})
	conv := "irc:" + d.cfg.IRCServer + ":#tcpdirect"
	if err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "a", Conversation: conv, Text: "one",
	}); err != nil {
		t.Fatal(err)
	}
	err := d.handlePubsubCommand(apiserver.Command{
		Type: "message", ClientID: "b", Conversation: conv, Text: "two",
	})
	if err == nil {
		t.Fatal("overflow publish accepted")
	}
	if got := d.outboxStore.PendingCount(); got != 1 {
		t.Fatalf("pending = %d, want 1 (no drop-oldest)", got)
	}
}

func TestMarkReadPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	d1, _, _ := daemonInDir(t, dir, nil)
	conv := "irc:" + d1.cfg.IRCServer + ":#tcpdirect"
	if _, err := d1.handleMarkRead("oz", conv, "ev-42"); err != nil {
		t.Fatal(err)
	}
	d1.outboxStore.Close()

	d2, _, _ := daemonInDir(t, dir, nil)
	if got := d2.apiServer.MarkRead("oz", conv); got != "ev-42" {
		t.Fatalf("hello marker after restart = %q", got)
	}
}
