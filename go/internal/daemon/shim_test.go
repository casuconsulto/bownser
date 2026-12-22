// f30 /ai deprecated shim (ptest mention-wake): /ai translates
// to ordinary irc — deprecation notice + tacitus mention — and
// no bidipoqo path remains in the daemon.
package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

func shimDaemon(t *testing.T, shimChannels []string) (*Daemon, *fakeAPI, *fakeIRC) {
	t.Helper()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	cfg := testConfig(t.TempDir())
	cfg.AIShimChannels = shimChannels
	d := New(Options{
		Config: cfg, API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
	})
	fake := &fakeIRC{}
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: fake.send, Delay: time.Millisecond,
		OnAck: d.handleAck, OnEcho: d.handleOutboundEcho,
		Logf: func(string, ...any) {},
	})
	d.sendQueue.Start()
	t.Cleanup(d.sendQueue.Stop)
	return d, api, fake
}

// dispatchShim runs one outbound item through submitOutbound the
// way persist.dispatchLocal does, then waits for the queue.
func dispatchShim(t *testing.T, d *Daemon, mid, channel, text, kind string) {
	t.Helper()
	d.markInFlight(mid)
	if msg := d.submitOutbound(mid, channel, text, kind, nil, nil); msg != nil {
		d.sendQueue.Enqueue(*msg)
	}
	waitUntil(t, "shim queue drain", func() bool {
		return d.sendQueue.PendingCount() == 0
	})
	time.Sleep(30 * time.Millisecond)
}

func TestAIShimChannelNoticeThenMention(t *testing.T) {
	d, api, fake := shimDaemon(t, nil)
	dispatchShim(t, d, "m1", "#hardchats-test", "/ai what is up", "message")
	lines := fake.all()
	want := []string{
		"PRIVMSG #hardchats-test :/ai is deprecated — mentioning tacitus instead",
		"PRIVMSG #hardchats-test :tacitus: what is up",
	}
	if len(lines) != len(want) || lines[0] != want[0] || lines[1] != want[1] {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	if ids := shimAckedIDs(api); len(ids) != 1 || ids[0] != "m1" {
		t.Fatalf("acks = %v, want [m1] after mention line", ids)
	}
}

func TestAIShimBarePings(t *testing.T) {
	d, _, fake := shimDaemon(t, nil)
	dispatchShim(t, d, "m1", "#hardchats-test", "/ai", "message")
	lines := fake.all()
	if len(lines) != 2 || !strings.HasSuffix(lines[1], ":tacitus: ping") {
		t.Fatalf("lines = %q", lines)
	}
}

func TestAIShimDMPrivmsgsTacitusDirectly(t *testing.T) {
	d, _, fake := shimDaemon(t, nil)
	dispatchShim(t, d, "m1", "alice", "/ai secret question", "message")
	lines := fake.all()
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	if !strings.HasPrefix(lines[0], "PRIVMSG alice :/ai is deprecated") {
		t.Fatalf("notice line = %q", lines[0])
	}
	if lines[1] != "PRIVMSG tacitus :tacitus: secret question" {
		t.Fatalf("mention line = %q, want privmsg to tacitus", lines[1])
	}
}

func TestAIShimStagingAllowlist(t *testing.T) {
	d, _, fake := shimDaemon(t, []string{"#hardchats-test"})
	// outside the staging list /ai is plain chat for now
	dispatchShim(t, d, "m1", "#tcpdirect", "/ai hello", "message")
	if lines := fake.all(); len(lines) != 1 ||
		lines[0] != "PRIVMSG #tcpdirect :/ai hello" {
		t.Fatalf("staging lines = %q", lines)
	}
	dispatchShim(t, d, "m2", "#hardchats-test", "/ai hello", "message")
	lines := fake.all()
	if len(lines) != 3 || !strings.Contains(lines[1], "deprecated") {
		t.Fatalf("staging lines = %q", lines)
	}
}

func TestAIShimRawAndChildUnintercepted(t *testing.T) {
	d, _, fake := shimDaemon(t, nil)
	dispatchShim(t, d, "m1", "#hardchats-test", "/ai raw line", "raw")
	if lines := fake.all(); len(lines) != 1 ||
		lines[0] != "/ai raw line" {
		t.Fatalf("raw lines = %q", lines)
	}
}

func TestParseAIShim(t *testing.T) {
	for _, tc := range []struct {
		text   string
		prompt string
		ok     bool
	}{
		{"/ai hi there", "hi there", true},
		{"/ai", "", true},
		{"/AI hi", "hi", true},
		{"  /ai hi  ", "hi", true},
		{"/airplane", "", false},
		{"hello /ai hi", "", false},
		{"//ai hi", "", false},
		{"", "", false},
	} {
		prompt, ok := parseAIShim(tc.text)
		if ok != tc.ok || prompt != tc.prompt {
			t.Errorf("parseAIShim(%q) = %q,%v want %q,%v",
				tc.text, prompt, ok, tc.prompt, tc.ok)
		}
	}
}

func shimAckedIDs(api *fakeAPI) []string {
	api.mu.Lock()
	defer api.mu.Unlock()
	var ids []string
	for _, batch := range api.acks {
		ids = append(ids, batch...)
	}
	return ids
}
