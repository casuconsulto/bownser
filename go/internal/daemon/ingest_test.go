// f6 ingest pipeline, translated from tests/test_daemon_integration.py
// (inbound buffering, retry/bounds, users snapshot, names, prefix).
package daemon

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiclient"
	"github.com/casuconsulto/bownser/go/internal/channelstate"
	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/irc"
)

type fakeAPI struct {
	mu          sync.Mutex
	ingestOK    bool
	batches     [][]*irc.Event
	usersCalls  []map[string][]channelstate.User
	statuses    []*irc.Status
	outbox      []apiclient.OutboxItem
	outboxOnce  bool
	outboxErr   bool
	outboxWaits []int
	outboxHold  time.Duration // simulated server hold on empty
	acks        [][]string
	ackOK       bool
}

func newFakeAPI() *fakeAPI { return &fakeAPI{ingestOK: true, ackOK: true} }

func (f *fakeAPI) Ingest(events []*irc.Event, users map[string][]channelstate.User, status *irc.Status) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches = append(f.batches, append([]*irc.Event(nil), events...))
	f.usersCalls = append(f.usersCalls, users)
	f.statuses = append(f.statuses, status)
	return f.ingestOK
}

func (f *fakeAPI) GetOutboxWait(waitSec int) ([]apiclient.OutboxItem, bool) {
	f.mu.Lock()
	f.outboxWaits = append(f.outboxWaits, waitSec)
	hold := f.outboxHold
	if f.outboxErr {
		f.mu.Unlock()
		return nil, false
	}
	items := append([]apiclient.OutboxItem(nil), f.outbox...)
	if f.outboxOnce {
		// real api removes acked items; draining after first poll
		// models that and keeps ack-then-repoll from resending
		f.outbox = nil
	}
	f.mu.Unlock()
	if len(items) == 0 && hold > 0 {
		time.Sleep(hold) // server held the long-poll, still empty
	}
	return items, true
}

func (f *fakeAPI) Ack(ids []string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks = append(f.acks, append([]string(nil), ids...))
	return f.ackOK
}

func (f *fakeAPI) setIngestOK(ok bool) {
	f.mu.Lock()
	f.ingestOK = ok
	f.mu.Unlock()
}

func testConfig(dir string) config.Config {
	return config.Config{
		IRCServer: "127.0.0.1", IRCPort: 6667, IRCTLS: false,
		IRCNick: "test_bouncer", IRCUser: "test_bouncer",
		IRCRealname: "test", IRCChannels: []string{"#test_chan"},
		BouncerAPIBase: "https://mock.invalid/bouncer", BouncerAPIToken: "tok",
		IngestFlushMS: 50, OutboxPollMS: 50,
		MaxHistoryPerChan: 500, MaxIngestBufferSize: 10,
		IRCSendDelayMS:        20,
		BurstDetectionEnabled: false, BurstWindowSec: 1.5, BurstMaxSize: 100,
		ArtModelShadowEnabled: false,
		LogDir:                dir,
	}
}

func newTestDaemon(t *testing.T) (*Daemon, *fakeAPI, *fakeAPI) {
	t.Helper()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	d := New(Options{
		Config:    testConfig(t.TempDir()),
		API:       api,
		OutboxAPI: outboxAPI,
		Logf:      func(string, ...any) {},
	})
	return d, api, outboxAPI
}

func ev(id string, ts float64, typ, channel, nick, text string) *irc.Event {
	return &irc.Event{
		ID: id, TS: ts, Type: typ, Channel: channel, Nick: nick,
		Target: channel, Text: text,
	}
}

func TestInboundBufferingAndBatchFlush(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	d.HandleEvent(ev("id-1", 100, "privmsg", "#test_chan", "alice", "msg 1"))
	d.HandleEvent(ev("id-2", 101, "privmsg", "#test_chan", "bob", "msg 2"))
	d.HandleEvent(ev("id-3", 102, "join", "#test_chan", "charlie", ""))
	if d.bufferLen() != 3 {
		t.Fatalf("buffer = %d, want 3", d.bufferLen())
	}
	d.FlushIngest()
	if len(api.batches) != 1 || len(api.batches[0]) != 3 {
		t.Fatalf("batches = %v", api.batches)
	}
	if d.bufferLen() != 0 {
		t.Fatalf("buffer after flush = %d", d.bufferLen())
	}
}

func TestInboundRetryAndBoundedCapacity(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	api.setIngestOK(false)
	for i := range 5 {
		d.HandleEvent(ev("id-"+itoa(i), 100+float64(i), "privmsg", "#test_chan", "u", "m"))
	}
	if d.bufferLen() != 5 {
		t.Fatalf("buffer = %d", d.bufferLen())
	}
	d.FlushIngest() // fails -> re-queued
	if d.bufferLen() != 5 {
		t.Fatalf("buffer after failed flush = %d, want 5", d.bufferLen())
	}
	for i := 5; i < 15; i++ {
		d.HandleEvent(ev("id-"+itoa(i), 100+float64(i), "privmsg", "#test_chan", "u", "m"))
	}
	if d.bufferLen() != 10 {
		t.Fatalf("buffer = %d, want cap 10", d.bufferLen())
	}
	ids := d.bufferIDs()
	if !contains(ids, "id-14") {
		t.Fatalf("newest dropped: %v", ids)
	}
	if contains(ids, "id-0") {
		t.Fatalf("oldest kept past cap: %v", ids)
	}
	// api returns: buffered events ingest
	api.setIngestOK(true)
	d.FlushIngest()
	if d.bufferLen() != 0 {
		t.Fatalf("buffer after recovery flush = %d", d.bufferLen())
	}
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}

func contains(s []string, want string) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}

func TestFlushBatchCap200(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	d.cfg.MaxIngestBufferSize = 5000
	d.bufferCap = 5000
	for i := range 250 {
		d.appendToIngest([]*irc.Event{ev("id", float64(i), "privmsg", "#c", "u", "m")})
	}
	d.FlushIngest()
	if len(api.batches) != 1 || len(api.batches[0]) != 200 {
		t.Fatalf("batch sizes = %d batches", len(api.batches))
	}
	if d.bufferLen() != 50 {
		t.Fatalf("remaining = %d, want 50", d.bufferLen())
	}
}

func TestUsersSnapshotRidesWithFlush(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	d.HandleEvent(ev("id-j", 100, "join", "#test_chan", "alice", ""))
	d.FlushIngest()
	if len(api.batches) != 1 {
		t.Fatalf("calls = %d", len(api.batches))
	}
	users := api.usersCalls[0]
	if len(users["#test_chan"]) != 1 || users["#test_chan"][0].Nick != "alice" ||
		users["#test_chan"][0].Modes != "" || users["#test_chan"][0].Prefix != "" {
		t.Fatalf("users = %v", users)
	}
	// dirty cleared: second flush posts nothing
	d.FlushIngest()
	if len(api.batches) != 1 {
		t.Fatalf("calls after clean flush = %d", len(api.batches))
	}
	// mode change rides along with its log line
	d.HandleEvent(ev("id-m", 101, "mode", "#test_chan", "alice", "+v alice"))
	d.FlushIngest()
	if len(api.batches) != 2 || len(api.batches[1]) != 1 || api.batches[1][0].Type != "mode" {
		t.Fatalf("mode flush = %v", api.batches)
	}
	if api.usersCalls[1]["#test_chan"][0].Modes != "v" ||
		api.usersCalls[1]["#test_chan"][0].Prefix != "+" {
		t.Fatalf("users after mode = %v", api.usersCalls[1])
	}
}

func TestUsersDirtySurvivesFailedFlush(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	api.setIngestOK(false)
	d.HandleEvent(ev("id-j", 100, "join", "#test_chan", "alice", ""))
	d.FlushIngest()
	api.setIngestOK(true)
	d.FlushIngest()
	if len(api.batches) != 2 {
		t.Fatalf("calls = %d", len(api.batches))
	}
	if api.usersCalls[1] == nil {
		t.Fatal("users snapshot lost after failed flush")
	}
}

func TestNamesEventsUpdateStateNotLog(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	names := ev("id-n", 100, "names", "#test_chan", "", "")
	names.Extra = map[string]any{"names": []string{"@alice", "bob"}}
	d.HandleEvent(names)
	d.HandleEvent(ev("id-e", 101, "names_end", "#test_chan", "", ""))
	if d.bufferLen() != 0 {
		t.Fatalf("names entered ingest buffer: %d", d.bufferLen())
	}
	d.FlushIngest()
	if len(api.batches) != 1 || len(api.batches[0]) != 0 {
		t.Fatalf("flush = %v", api.batches)
	}
	users := api.usersCalls[0]["#test_chan"]
	if len(users) != 2 || users[0].Nick != "alice" || users[0].Modes != "o" ||
		users[0].Prefix != "@" || users[1].Nick != "bob" {
		t.Fatalf("users = %v", users)
	}
}

func TestMessageCarriesAuthorPrefixAtReceipt(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	names := ev("id-n", 100, "names", "#test_chan", "", "")
	names.Extra = map[string]any{"names": []string{"@alice", "bob"}}
	d.HandleEvent(names)
	d.HandleEvent(ev("id-e", 100, "names_end", "#test_chan", "", ""))
	d.HandleEvent(ev("id-1", 101, "privmsg", "#test_chan", "alice", "hello"))
	d.HandleEvent(ev("id-2", 102, "privmsg", "#test_chan", "bob", "hi"))
	buffered := d.bufferEvents()
	if buffered[0].Prefix == nil || *buffered[0].Prefix != "@" {
		t.Fatalf("alice prefix = %v", buffered[0].Prefix)
	}
	if buffered[1].Prefix == nil || *buffered[1].Prefix != "" {
		t.Fatalf("bob prefix = %v", buffered[1].Prefix)
	}
	d.HandleEvent(ev("id-m", 103, "mode", "#test_chan", "alice", "-o alice"))
	if *buffered[0].Prefix != "@" {
		t.Fatal("stored prefix rewritten by later mode change")
	}
	d.HandleEvent(ev("id-3", 104, "privmsg", "#test_chan", "alice", "again"))
	last := d.bufferEvents()
	if *last[len(last)-1].Prefix != "" {
		t.Fatalf("post-deop prefix = %q", *last[len(last)-1].Prefix)
	}
}

func TestArtBurstReductionIntegration(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	// enable burst with fast window, as the python test does
	d.burst = newBurstForTest(d, 500*time.Millisecond)
	artLines := []string{
		"██████╗  ██████╗ ",
		"██╔══██╗██╔═══██╗",
		"██████╔╝██║   ██║",
		"██╔══██╗╚██████╔╝",
	}
	for i, line := range artLines {
		d.HandleEvent(ev("art-"+itoa(i), 100+float64(i), "privmsg", "#test_chan", "ascii_artist", line))
	}
	deadline := time.Now().Add(3 * time.Second)
	for d.bufferLen() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if d.bufferLen() != 1 {
		t.Fatalf("buffer = %d, want 1 summary", d.bufferLen())
	}
	summary := d.bufferEvents()[0]
	if !strings.Contains(summary.Text, "ansi art block: 4 lines from ascii_artist") {
		t.Fatalf("summary text %q", summary.Text)
	}
	if strings.Join(summary.ArtLines, "\x00") != strings.Join(artLines, "\x00") {
		t.Fatalf("art_lines = %q", summary.ArtLines)
	}
	if !summary.IsArt || summary.BurstCount != 4 {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.ArtIDs != nil {
		t.Fatal("art_ids leaked into ingest buffer")
	}
	d.FlushIngest()
	if len(api.batches) != 1 || len(api.batches[0]) != 1 {
		t.Fatalf("ingested = %v", api.batches)
	}
	if strings.Join(api.batches[0][0].ArtLines, "\x00") != strings.Join(artLines, "\x00") {
		t.Fatal("art_lines lost in flush")
	}
}

func TestHeartbeatPostsStatusOnlyWhenConnected(t *testing.T) {
	d, api, _ := newTestDaemon(t)
	d.connectedFn = func() bool { return false }
	d.heartbeatOnce()
	if len(api.batches) != 0 {
		t.Fatal("heartbeat posted while disconnected")
	}
	d.connectedFn = func() bool { return true }
	d.heartbeatOnce()
	if len(api.batches) != 1 || len(api.batches[0]) != 0 {
		t.Fatalf("heartbeat batches = %v", api.batches)
	}
	status := api.statuses[0]
	if status == nil || status.Nick != "test_bouncer" || status.Server != "127.0.0.1" {
		t.Fatalf("status = %+v", status)
	}
}
