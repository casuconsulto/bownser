// f5 burst manager, translated from tests/test_burst.py.
package burst

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/irc"
)

type collector struct {
	mu     sync.Mutex
	events []*irc.Event
}

func (c *collector) emit(events []*irc.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, events...)
}

func (c *collector) all() []*irc.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*irc.Event(nil), c.events...)
}

func (c *collector) waitFor(t *testing.T, n int) []*irc.Event {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := c.all(); len(got) >= n {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("waited for %d events, got %d", n, len(c.all()))
	return nil
}

func chatEv(id, nick, text string) *irc.Event {
	return &irc.Event{
		ID: id, Type: "privmsg", Channel: "#chan", Nick: nick,
		Target: "#chan", Text: text, TS: 1000,
	}
}

func TestNormalChatBurstEmittedIndividually(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{Emit: c.emit, Window: 250 * time.Millisecond, Enabled: true})
	m.IngestEvent(chatEv("1", "alice", "hello"))
	m.IngestEvent(chatEv("2", "alice", "how are you?"))
	if len(c.all()) != 0 {
		t.Fatal("emitted before window expired")
	}
	got := c.waitFor(t, 2)
	if got[0].ID != "1" || got[1].ID != "2" {
		t.Fatalf("ids %q %q", got[0].ID, got[1].ID)
	}
}

func TestArtBurstCollapsesToSummary(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{Emit: c.emit, Window: 250 * time.Millisecond, Enabled: true})
	for i, line := range []string{"  /\\_/\\  ", " ( o.o ) ", "  > ^ <  "} {
		ev := chatEv(string(rune('0'+i)), "art_bot", line)
		ev.TS = 1000 + float64(i)
		m.IngestEvent(ev)
	}
	got := c.waitFor(t, 1)
	time.Sleep(100 * time.Millisecond)
	got = c.all()
	if len(got) != 1 {
		t.Fatalf("emitted %d events, want 1 summary", len(got))
	}
	s := got[0]
	if !s.IsArt || s.BurstCount != 3 || s.Nick != "art_bot" || s.Channel != "#chan" {
		t.Fatalf("summary = %+v", s)
	}
	if !strings.Contains(s.Text, "ansi art block: 3 lines from art_bot") {
		t.Fatalf("summary text %q", s.Text)
	}
	if s.ID != "art-0-3" || s.TS != 1000 || s.Type != "privmsg" || s.Target != "#chan" {
		t.Fatalf("summary identity = %+v", s)
	}
	if s.Prefix == nil {
		t.Fatal("summary prefix must serialize (python always sets it)")
	}
}

func TestArtSummaryCarriesRawLinesVerbatim(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{Emit: c.emit, Window: 250 * time.Millisecond, Enabled: true})
	lines := []string{
		"\x0304,01  ██████╗  ",
		"\x02  ██╔══██╗\x0f",
		"",
		"   ╚██████╔╝   ",
	}
	for i, line := range lines {
		ev := chatEv("raw-"+string(rune('0'+i)), "art_bot", line)
		ev.TS = 1000 + float64(i)
		m.IngestEvent(ev)
	}
	got := c.waitFor(t, 1)
	s := got[0]
	if !s.IsArt || s.BurstCount != 4 {
		t.Fatalf("summary = %+v", s)
	}
	if strings.Join(s.ArtLines, "\x00") != strings.Join(lines, "\x00") {
		t.Fatalf("art_lines = %q, want %q", s.ArtLines, lines)
	}
	if strings.Join(s.ArtIDs, ",") != "raw-0,raw-1,raw-2,raw-3" {
		t.Fatalf("art_ids = %v", s.ArtIDs)
	}
}

func TestSingleLineArtHasNoArtLines(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{Emit: c.emit, Window: 250 * time.Millisecond, Enabled: true})
	m.IngestEvent(chatEv("one", "art_bot", "██████╗"))
	got := c.waitFor(t, 1)
	if !got[0].IsArt || got[0].ArtLines != nil || got[0].Text != "██████╗" {
		t.Fatalf("single = %+v", got[0])
	}
	if got[0].ArtReason != "single_line_art" {
		t.Fatalf("art_reason = %q", got[0].ArtReason)
	}
}

func TestHugeArtBurstCapsLinesButNotCount(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{
		Emit: c.emit, Window: 250 * time.Millisecond, Enabled: true,
		MaxBurstSize: 500,
	})
	n := ArtLinesMaxLines + 50
	for i := range n {
		ev := chatEv("big", "art_bot", strings.Repeat("█", 700))
		ev.ID = "big-" + strings.Repeat("x", 0) + itoa(i)
		m.IngestEvent(ev)
	}
	got := c.waitFor(t, 1)
	s := got[0]
	if s.BurstCount != n {
		t.Fatalf("burst_count = %d, want %d", s.BurstCount, n)
	}
	if len(s.ArtLines) > ArtLinesMaxLines {
		t.Fatalf("art_lines %d > cap", len(s.ArtLines))
	}
	total := 0
	for _, l := range s.ArtLines {
		if len([]rune(l)) > ArtLinesMaxLineChars {
			t.Fatalf("line %d chars > cap", len([]rune(l)))
		}
		total += len([]rune(l))
	}
	if total > ArtLinesMaxTotalChars {
		t.Fatalf("total %d > cap", total)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestCapArtLinesTruncatesAtTotalBudget(t *testing.T) {
	lines := make([]string, 100)
	for i := range lines {
		lines[i] = strings.Repeat("x", 600)
	}
	capped := CapArtLines(lines)
	total := 0
	for _, l := range capped {
		total += len([]rune(l))
	}
	if total != ArtLinesMaxTotalChars {
		t.Fatalf("total = %d, want %d", total, ArtLinesMaxTotalChars)
	}
	verbatim := CapArtLines([]string{"  a", "", "\x0304b  "})
	if strings.Join(verbatim, "|") != "  a||\x0304b  " {
		t.Fatalf("verbatim = %q", verbatim)
	}
}

func TestNonChatEventsPassThroughImmediately(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{Emit: c.emit, Window: 500 * time.Millisecond, Enabled: true})
	m.IngestEvent(&irc.Event{ID: "j1", Type: "join", Channel: "#chan", Nick: "bob"})
	if len(c.all()) != 1 || c.all()[0].ID != "j1" {
		t.Fatalf("emitted = %v", c.all())
	}
	// chat without channel or nick also passes through (python guard)
	m.IngestEvent(&irc.Event{ID: "dm", Type: "privmsg", Nick: "bob", Text: "hi"})
	m.IngestEvent(&irc.Event{ID: "nonick", Type: "privmsg", Channel: "#chan", Text: "hi"})
	if len(c.all()) != 3 {
		t.Fatalf("emitted = %d, want 3", len(c.all()))
	}
}

func TestDisabledManagerPassesEverythingThrough(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{Emit: c.emit, Window: time.Second, Enabled: false})
	m.IngestEvent(chatEv("1", "alice", "██████"))
	if len(c.all()) != 1 {
		t.Fatal("disabled manager buffered")
	}
}

func TestFlushAllOnShutdown(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{Emit: c.emit, Window: 5 * time.Second, Enabled: true})
	m.IngestEvent(chatEv("1", "charlie", "hey"))
	if len(c.all()) != 0 {
		t.Fatal("emitted early")
	}
	m.FlushAll()
	if len(c.all()) != 1 || c.all()[0].ID != "1" {
		t.Fatalf("after flush = %v", c.all())
	}
	// after flush_all the manager is stopped: python emits directly
	m.IngestEvent(chatEv("2", "charlie", "again"))
	if len(c.all()) != 2 {
		t.Fatal("post-flush event not emitted immediately")
	}
}

func TestMaxBurstSizeFlushesImmediately(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{
		Emit: c.emit, Window: 5 * time.Second, Enabled: true, MaxBurstSize: 3,
	})
	for i := range 3 {
		m.IngestEvent(chatEv(itoa(i), "alice", "hello there friend"))
	}
	got := c.waitFor(t, 3)
	if len(got) != 3 {
		t.Fatalf("got %d", len(got))
	}
}

func runBurst(t *testing.T, m *Manager, c *collector, lines []string) []*irc.Event {
	t.Helper()
	for i, line := range lines {
		ev := chatEv(itoa(i), "alice", line)
		ev.TS = 1000 + float64(i)
		m.IngestEvent(ev)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(c.all()) > 0 {
			// settle: summary is one emit, chat is one emit of all
			time.Sleep(50 * time.Millisecond)
			return c.all()
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("burst never emitted")
	return nil
}

func TestShadowDoesNotChangeEmittedEvents(t *testing.T) {
	dir := t.TempDir()
	shadowPath := filepath.Join(dir, "shadow.ndjson")

	plainC := &collector{}
	plain := NewManager(Options{Emit: plainC.emit, Window: 250 * time.Millisecond, Enabled: true})
	plainOut := runBurst(t, plain, plainC, shadowChat)

	shadowC := &collector{}
	shadow := NewManager(Options{
		Emit: shadowC.emit, Window: 250 * time.Millisecond, Enabled: true,
		ShadowEnabled: true, ShadowLogPath: shadowPath,
		ShadowScorer: func(lines []string) (float64, error) { return 0.99, nil },
	})
	shadowOut := runBurst(t, shadow, shadowC, shadowChat)

	if len(plainOut) != len(shadowOut) {
		t.Fatalf("plain %d vs shadow %d events", len(plainOut), len(shadowOut))
	}
	for i := range plainOut {
		if plainOut[i].Text != shadowOut[i].Text || plainOut[i].IsArt != shadowOut[i].IsArt {
			t.Fatalf("event %d differs: %+v vs %+v", i, plainOut[i], shadowOut[i])
		}
	}
	data, err := os.ReadFile(shadowPath)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &record); err != nil {
		t.Fatal(err)
	}
	if record["rule_is_art"] != false || record["model_is_art"] != true || record["agree"] != false {
		t.Fatalf("shadow record = %v", record)
	}
	lines, _ := record["lines"].([]any)
	if len(lines) != len(shadowChat) || lines[0] != shadowChat[0] {
		t.Fatalf("shadow lines = %v", record["lines"])
	}
	// default threshold for injected scorer is 0.5 (python)
	if record["model_threshold"] != 0.5 {
		t.Fatalf("model_threshold = %v", record["model_threshold"])
	}
}

func TestShadowFailureFailsOpenToRules(t *testing.T) {
	c := &collector{}
	m := NewManager(Options{
		Emit: c.emit, Window: 250 * time.Millisecond, Enabled: true,
		ShadowEnabled: true,
		ShadowScorer: func(lines []string) (float64, error) {
			return 0, errors.New("model broke")
		},
	})
	out := runBurst(t, m, c, gRows())
	if len(out) != 1 || !out[0].IsArt || out[0].ArtReason != "repeated_char_art" {
		t.Fatalf("out = %+v", out)
	}
}

func TestShadowDefaultModelScoresAndLogs(t *testing.T) {
	dir := t.TempDir()
	shadowPath := filepath.Join(dir, "shadow.ndjson")
	c := &collector{}
	m := NewManager(Options{
		Emit: c.emit, Window: 250 * time.Millisecond, Enabled: true,
		ShadowEnabled: true, ShadowLogPath: shadowPath,
	})
	out := runBurst(t, m, c, gRows())
	if len(out) != 1 || !out[0].IsArt {
		t.Fatalf("out = %+v", out)
	}
	data, err := os.ReadFile(shadowPath)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &record); err != nil {
		t.Fatal(err)
	}
	if record["agree"] != true || record["model_threshold"] != 0.35 {
		t.Fatalf("record = %v", record)
	}
	if score, _ := record["model_score"].(float64); score < 0.35 {
		t.Fatalf("model_score = %v", record["model_score"])
	}
}
