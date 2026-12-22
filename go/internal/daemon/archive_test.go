// f9 daemon ndjson wiring: raw lines as they arrive, art summary
// with art_ids, names logged to disk but not ingest, echoes logged.
package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

func readNDJSON(t *testing.T, dir string) []map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "irc-*.ndjson"))
	if err != nil || len(files) != 1 {
		t.Fatalf("ndjson files = %v err %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("bad ndjson line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func TestArtBurstNDJSONRawPlusSummary(t *testing.T) {
	dir := t.TempDir()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	cfg := testConfig(dir)
	d := New(Options{
		Config: cfg, API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
	})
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
	waitUntil(t, "summary buffered", func() bool { return d.bufferLen() == 1 })

	logged := readNDJSON(t, dir)
	if len(logged) != 5 {
		t.Fatalf("logged %d records, want 4 raw + 1 summary", len(logged))
	}
	for i, line := range artLines {
		if logged[i]["text"] != line {
			t.Fatalf("raw %d = %v", i, logged[i]["text"])
		}
	}
	summary := logged[4]
	lines, _ := summary["art_lines"].([]any)
	if len(lines) != 4 || lines[0] != artLines[0] {
		t.Fatalf("summary art_lines = %v", summary["art_lines"])
	}
	ids, _ := summary["art_ids"].([]any)
	if len(ids) != 4 || ids[0] != "art-0" || ids[3] != "art-3" {
		t.Fatalf("summary art_ids = %v", summary["art_ids"])
	}
}

func TestNamesLoggedToNDJSONNotIngest(t *testing.T) {
	dir := t.TempDir()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	d := New(Options{
		Config: testConfig(dir), API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
	})
	names := ev("id-n", 100, "names", "#test_chan", "", "")
	names.Extra = map[string]any{"names": []string{"@alice", "bob"}}
	d.HandleEvent(names)
	d.HandleEvent(ev("id-e", 101, "names_end", "#test_chan", "", ""))
	if d.bufferLen() != 0 {
		t.Fatal("names in ingest buffer")
	}
	logged := readNDJSON(t, dir)
	if len(logged) != 2 || logged[0]["type"] != "names" || logged[1]["type"] != "names_end" {
		t.Fatalf("logged = %v", logged)
	}
}

func TestEchoLoggedToNDJSON(t *testing.T) {
	dir := t.TempDir()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	d := New(Options{
		Config: testConfig(dir), API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
	})
	d.handleOutboundEcho(
		sendqueue.Message{ID: "m1", Channel: "#test_chan", Text: "hey", Kind: "privmsg"},
		"PRIVMSG #test_chan :hey")
	logged := readNDJSON(t, dir)
	if len(logged) != 1 || logged[0]["echo"] != true || logged[0]["text"] != "hey" {
		t.Fatalf("logged = %v", logged)
	}
}

func TestInboundPrefixInNDJSON(t *testing.T) {
	dir := t.TempDir()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	d := New(Options{
		Config: testConfig(dir), API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
	})
	names := ev("id-n", 100, "names", "#test_chan", "", "")
	names.Extra = map[string]any{"names": []string{"@alice"}}
	d.HandleEvent(names)
	d.HandleEvent(ev("id-e", 100, "names_end", "#test_chan", "", ""))
	d.HandleEvent(ev("id-1", 101, "privmsg", "#test_chan", "alice", "hello"))
	logged := readNDJSON(t, dir)
	last := logged[len(logged)-1]
	if last["prefix"] != "@" {
		t.Fatalf("ndjson prefix = %v", last["prefix"])
	}
}

// brain-attach refresh re-sends TOPIC; unchanged topic must not
// emit another row (dec 16 2026 screenshot: topic repeated per
// brain restart). a changed topic still emits.
func TestUnchangedTopicRefreshSuppressed(t *testing.T) {
	dir := t.TempDir()
	d := New(Options{
		Config: testConfig(dir), API: newFakeAPI(), OutboxAPI: newFakeAPI(),
		Logf: func(string, ...any) {},
	})
	reply := ev("t1", 100, "topic", "#test_chan", "ircd.chat", "welcome")
	reply.Extra = map[string]any{"topic_reply": true}
	d.HandleEvent(reply)
	reply2 := ev("t2", 101, "topic", "#test_chan", "ircd.chat", "welcome")
	reply2.Extra = map[string]any{"topic_reply": true}
	d.HandleEvent(reply2)
	d.HandleEvent(ev("t3", 102, "topic", "#test_chan", "alice", "new topic"))
	if got := d.state.Topic("#test_chan"); got != "new topic" {
		t.Fatalf("state topic = %q", got)
	}
	logged := readNDJSON(t, dir)
	if len(logged) != 1 {
		t.Fatalf("logged %d topic records, want 1 (change only, replies state-only)", len(logged))
	}
}
