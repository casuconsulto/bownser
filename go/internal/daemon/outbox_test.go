// f7 outbox loop + cadence + echo + intercept, translated from
// tests/test_outbox_cadence.py and test_daemon_integration.py
// (outbound polling/pacing/ack, echo prefix).
package daemon

import (
	"context"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiclient"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

func TestNextOutboxInterval(t *testing.T) {
	fast := 0.3
	now := 1000.0
	if got := nextOutboxInterval(now, now-1, outboxIdleMaxSec, fast); got != fast {
		t.Fatalf("inside window = %v", got)
	}
	if got := nextOutboxInterval(now, now-outboxActivityWindowSec, 2.0, fast); got != fast {
		t.Fatalf("window edge = %v", got)
	}
	stale := now - outboxActivityWindowSec - 1
	if got := nextOutboxInterval(now, stale, fast, fast); math.Abs(got-(fast+outboxIdleRampSec)) > 1e-9 {
		t.Fatalf("ramp from fast = %v", got)
	}
	if got := nextOutboxInterval(now, stale, 1.0, fast); math.Abs(got-(1.0+outboxIdleRampSec)) > 1e-9 {
		t.Fatalf("ramp from 1 = %v", got)
	}
	stale = now - outboxActivityWindowSec - 60
	if got := nextOutboxInterval(now, stale, outboxIdleMaxSec, fast); got != outboxIdleMaxSec {
		t.Fatalf("ceiling = %v", got)
	}
	if got := nextOutboxInterval(now, stale, 99.0, fast); got != outboxIdleMaxSec {
		t.Fatalf("ceiling from 99 = %v", got)
	}
	interval := fast
	prev := 0.0
	for range 20 {
		interval = nextOutboxInterval(now, stale, interval, fast)
		if interval < prev {
			t.Fatalf("ramp decreased: %v < %v", interval, prev)
		}
		prev = interval
	}
	if interval != outboxIdleMaxSec {
		t.Fatalf("full ramp ends %v", interval)
	}
	if got := nextOutboxInterval(now, stale, 5.0, 5.0); got < 5.0 {
		t.Fatalf("operator slow interval sped up: %v", got)
	}
}

// fakeIRC captures send-queue output in place of the real client.
type fakeIRC struct {
	mu    sync.Mutex
	lines []string
}

func (f *fakeIRC) send(line string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines = append(f.lines, line)
	return nil
}

func (f *fakeIRC) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lines...)
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestOutboundPollingPacingAndAck(t *testing.T) {
	d, api, outboxAPI := newTestDaemon(t)
	fake := &fakeIRC{}
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: fake.send, Delay: 20 * time.Millisecond,
		OnAck: d.handleAck, OnEcho: d.handleOutboundEcho,
		Logf: func(string, ...any) {},
	})
	outboxAPI.outboxOnce = true
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "out-1", Channel: "#test_chan", Text: "Outbound 1", Kind: "privmsg"},
		{ID: "out-2", Channel: "#test_chan", Text: "Outbound 2\nLine B", Kind: "privmsg"},
	}
	d.connectedFn = func() bool { return true }
	d.sendQueue.Start()
	defer d.sendQueue.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.outboxLoop(ctx)

	waitUntil(t, "2 acks", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return len(api.acks) >= 2
	})
	lines := fake.all()
	want := []string{
		"PRIVMSG #test_chan :Outbound 1",
		"PRIVMSG #test_chan :Outbound 2",
		"PRIVMSG #test_chan :Line B",
	}
	if len(lines) != 3 {
		t.Fatalf("sent = %q", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("sent = %q", lines)
		}
	}
	// echo entered ingest buffer, full text per line (python shape)
	texts := []string{}
	for _, e := range d.bufferEvents() {
		texts = append(texts, e.Text)
		if !e.Echo {
			t.Fatalf("buffered event not echo: %+v", e)
		}
		if e.Nick != "test_bouncer" {
			t.Fatalf("echo nick = %q", e.Nick)
		}
		if !strings.HasPrefix(e.ID, "echo-out-") {
			t.Fatalf("echo id = %q", e.ID)
		}
	}
	if !contains(texts, "Outbound 1") || !contains(texts, "Outbound 2\nLine B") {
		t.Fatalf("echo texts = %q", texts)
	}
	// in-flight cleared after ack, so a redelivery would re-send;
	// while acked ids were in flight, duplicate polls were deduped
	// (only 3 lines sent despite repeated polls of the same outbox)
	d.inFlightMu.Lock()
	remaining := len(d.inFlight)
	d.inFlightMu.Unlock()
	if remaining != 0 {
		t.Fatalf("in-flight not cleared: %d", remaining)
	}
}

func TestOutboxSkipsPollWhileDisconnected(t *testing.T) {
	d, _, outboxAPI := newTestDaemon(t)
	outboxAPI.outboxOnce = true
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "out-1", Channel: "#c", Text: "hi", Kind: "privmsg"},
	}
	d.connectedFn = func() bool { return false }
	ctx, cancel := context.WithCancel(context.Background())
	go d.outboxLoop(ctx)
	time.Sleep(150 * time.Millisecond)
	cancel()
	if d.sendQueue.PendingCount() != 0 {
		t.Fatal("queued while disconnected")
	}
}

func TestInterceptHookConsumesAndOwnsAck(t *testing.T) {
	// f8 shape: hook consumes command-shaped items, they never
	// reach irc as chat, hook's ack clears in-flight.
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	var mu sync.Mutex
	var seen []string
	d := New(Options{
		Config: testConfig(t.TempDir()), API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
		Intercept: func(mid, channel, text string, ack func()) bool {
			if !strings.HasPrefix(text, "/ai") {
				return false
			}
			mu.Lock()
			seen = append(seen, mid+" "+channel+" "+text)
			mu.Unlock()
			go ack()
			return true
		},
	})
	fake := &fakeIRC{}
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: fake.send, Delay: time.Millisecond,
		OnAck: d.handleAck, OnEcho: d.handleOutboundEcho,
		Logf: func(string, ...any) {},
	})
	outboxAPI.outboxOnce = true
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "ai-1", Channel: "#test_chan", Text: "/ai do a thing", Kind: "message"},
		{ID: "chat-1", Channel: "#test_chan", Text: "plain chat", Kind: "message"},
		{ID: "raw-1", Channel: "#test_chan", Text: "/ai not a command in raw", Kind: "raw"},
	}
	d.connectedFn = func() bool { return true }
	d.sendQueue.Start()
	defer d.sendQueue.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.outboxLoop(ctx)

	waitUntil(t, "intercept + chat ack", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return len(api.acks) >= 3
	})
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "ai-1 #test_chan /ai do a thing" {
		t.Fatalf("intercepted = %v", seen)
	}
	lines := fake.all()
	for _, line := range lines {
		if strings.Contains(line, "do a thing") {
			t.Fatalf("/ai prompt reached irc: %q", lines)
		}
	}
	if !contains(lines, "PRIVMSG #test_chan :plain chat") {
		t.Fatalf("chat not sent: %q", lines)
	}
	// raw kind is never a slash command: sent verbatim
	if !contains(lines, "/ai not a command in raw") {
		t.Fatalf("raw not sent verbatim: %q", lines)
	}
}

func TestEchoCarriesOwnPrefix(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	d.stateMu.Lock()
	d.state.Add("#test_chan", "test_bouncer", map[byte]bool{'o': true})
	d.stateMu.Unlock()
	d.handleOutboundEcho(
		sendqueue.Message{ID: "m1", Channel: "#test_chan", Text: "hey", Kind: "privmsg"},
		"PRIVMSG #test_chan :hey")
	buffered := d.bufferEvents()
	echo := buffered[len(buffered)-1]
	if echo.Nick != "test_bouncer" || echo.Prefix == nil || *echo.Prefix != "@" {
		t.Fatalf("echo = %+v prefix %v", echo, echo.Prefix)
	}
	if echo.Type != "privmsg" || !echo.Echo {
		t.Fatalf("echo = %+v", echo)
	}
	// action echoes as action
	d.handleOutboundEcho(
		sendqueue.Message{ID: "m2", Channel: "#test_chan", Text: "waves", Kind: "action"},
		"PRIVMSG #test_chan :\x01ACTION waves\x01")
	buffered = d.bufferEvents()
	if buffered[len(buffered)-1].Type != "action" {
		t.Fatalf("action echo type = %q", buffered[len(buffered)-1].Type)
	}
}

func TestOutboxDedupesInFlightAcrossPolls(t *testing.T) {
	d, _, outboxAPI := newTestDaemon(t)
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "out-1", Channel: "#test_chan", Text: "once", Kind: "privmsg"},
	}
	d.connectedFn = func() bool { return true }
	// send queue not started: message stays in-flight, second poll
	// of the same item must not enqueue it again
	d.outboxCycle(context.Background(), 0.05, 0.05)
	d.outboxCycle(context.Background(), 0.05, 0.05)
	if d.sendQueue.PendingCount() != 1 {
		t.Fatalf("pending = %d, want 1 (deduped)", d.sendQueue.PendingCount())
	}
}

// dec 18 2026 (sweep item 8): long-poll outcomes. held empty
// re-issues at once, short empty (pre-long-poll relay) falls
// back to the cadence sleep, items drain immediately, and the
// loop always asks for the full hold.
func TestOutboxCycleWaitOutcomes(t *testing.T) {
	d, _, outboxAPI := newTestDaemon(t)
	d.connectedFn = func() bool { return true }
	ctx := context.Background()

	// short empty: server did not hold -> cadence fallback
	if _, outcome := d.outboxCycleWait(ctx, 0.05, 0.05, outboxLongPollSec); outcome != outboxShortEmpty {
		t.Fatalf("short empty outcome = %v", outcome)
	}

	// held empty: shrink the threshold, fake holds past it
	old := outboxHeldThresholdSec
	outboxHeldThresholdSec = 0.05
	defer func() { outboxHeldThresholdSec = old }()
	outboxAPI.outboxHold = 120 * time.Millisecond
	if _, outcome := d.outboxCycleWait(ctx, 0.05, 0.05, outboxLongPollSec); outcome != outboxHeldEmpty {
		t.Fatalf("held empty outcome = %v", outcome)
	}
	outboxAPI.outboxHold = 0

	// items: outcome + wait requested every time
	outboxAPI.outboxOnce = true
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "lp-1", Channel: "#c", Text: "hi", Kind: "privmsg"},
	}
	if _, outcome := d.outboxCycleWait(ctx, 0.05, 0.05, outboxLongPollSec); outcome != outboxItems {
		t.Fatalf("items outcome = %v", outcome)
	}
	outboxAPI.mu.Lock()
	waits := append([]int(nil), outboxAPI.outboxWaits...)
	outboxAPI.mu.Unlock()
	for _, w := range waits {
		if w != outboxLongPollSec {
			t.Fatalf("wait requested = %v, want all %d", waits, outboxLongPollSec)
		}
	}

	// disconnected: no request issued at all
	d.connectedFn = func() bool { return false }
	before := len(waits)
	if _, outcome := d.outboxCycleWait(ctx, 0.01, 0.05, outboxLongPollSec); outcome != outboxDisconnected {
		t.Fatalf("disconnected outcome = %v", outcome)
	}
	outboxAPI.mu.Lock()
	after := len(outboxAPI.outboxWaits)
	outboxAPI.mu.Unlock()
	if after != before {
		t.Fatal("request issued while disconnected")
	}
}

func TestOutboxLoopLongPollReissuesWithoutCadenceSleep(t *testing.T) {
	// held-empty cycles must re-issue immediately: with a fake
	// holding 60ms per cycle, several cycles land well inside
	// one old idle-cadence interval.
	d, _, outboxAPI := newTestDaemon(t)
	d.connectedFn = func() bool { return true }
	old := outboxHeldThresholdSec
	outboxHeldThresholdSec = 0.03
	defer func() { outboxHeldThresholdSec = old }()
	outboxAPI.outboxHold = 60 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	go d.outboxLoop(ctx)
	time.Sleep(350 * time.Millisecond)
	cancel()
	outboxAPI.mu.Lock()
	n := len(outboxAPI.outboxWaits)
	outboxAPI.mu.Unlock()
	if n < 4 {
		t.Fatalf("only %d long-poll cycles in 350ms; cadence sleep leaked in", n)
	}
}
