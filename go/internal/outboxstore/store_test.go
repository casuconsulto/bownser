// f22 persistent outbox journal, translated from
// tests/spec/persistent-outbox.ptest.
package outboxstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openTemp(t *testing.T, opts Options) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outbox.ndjson")
	s, err := Open(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	return s, path
}

func item(id, channel, text string) Item {
	return Item{ID: id, Source: "ws", ClientID: strings.TrimPrefix(id, "ws:"),
		Channel: channel, Text: text, Kind: "privmsg"}
}

func TestEnqueuePendingAckSurviveReopen(t *testing.T) {
	s, path := openTemp(t, Options{})
	for _, it := range []Item{item("ws:a", "#c", "one"), item("ws:b", "#c", "two"),
		item("kv-1", "#d", "three")} {
		res, err := s.Enqueue(it)
		if err != nil || res != Added {
			t.Fatalf("enqueue %s: %v %v", it.ID, res, err)
		}
	}
	if err := s.Ack("ws:a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	pending := s2.Pending()
	if len(pending) != 2 || pending[0].ID != "ws:b" || pending[1].ID != "kv-1" {
		t.Fatalf("pending after reopen = %+v", pending)
	}
	if pending[0].Text != "two" || pending[0].Channel != "#c" {
		t.Fatalf("item fields lost: %+v", pending[0])
	}
	// seq order preserved and monotonic across reopen
	if pending[0].Seq >= pending[1].Seq {
		t.Fatalf("seq order: %d >= %d", pending[0].Seq, pending[1].Seq)
	}
	res, err := s2.Enqueue(item("ws:c", "#c", "four"))
	if err != nil || res != Added {
		t.Fatalf("enqueue after reopen: %v %v", res, err)
	}
	p := s2.Pending()
	if p[len(p)-1].Seq <= pending[1].Seq {
		t.Fatalf("seq not monotonic across reopen: %+v", p)
	}
}

func TestDedupePendingAndAcked(t *testing.T) {
	s, path := openTemp(t, Options{})
	if res, _ := s.Enqueue(item("ws:a", "#c", "one")); res != Added {
		t.Fatal(res)
	}
	if res, err := s.Enqueue(item("ws:a", "#c", "one again")); err != nil || res != DuplicatePending {
		t.Fatalf("dup pending: %v %v", res, err)
	}
	if len(s.Pending()) != 1 || s.Pending()[0].Text != "one" {
		t.Fatalf("dup overwrote pending: %+v", s.Pending())
	}
	if err := s.Ack("ws:a"); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Enqueue(item("ws:a", "#c", "one")); err != nil || res != DuplicateAcked {
		t.Fatalf("dup acked: %v %v", res, err)
	}
	if len(s.Pending()) != 0 {
		t.Fatalf("acked dup requeued: %+v", s.Pending())
	}
	s.Close()

	// tombstone survives reopen (kv redelivery after kv-ack failure)
	s2, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if res, _ := s2.Enqueue(item("ws:a", "#c", "one")); res != DuplicateAcked {
		t.Fatalf("tombstone lost across reopen: %v", res)
	}
}

func TestTornTailTruncated(t *testing.T) {
	s, path := openTemp(t, Options{})
	s.Enqueue(item("ws:a", "#c", "one"))
	s.Enqueue(item("ws:b", "#c", "two"))
	s.Close()

	// simulate crash mid-append: partial line, no newline
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"crc":"deadbeef","data":{"op":"enq`); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s2, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(s2.Pending()) != 2 {
		t.Fatalf("pending after torn tail = %+v", s2.Pending())
	}
	// journal still appendable after truncation
	if res, err := s2.Enqueue(item("ws:c", "#c", "three")); err != nil || res != Added {
		t.Fatalf("enqueue after truncation: %v %v", res, err)
	}
	s2.Close()
	s3, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if len(s3.Pending()) != 3 {
		t.Fatalf("pending after re-reopen = %+v", s3.Pending())
	}
}

func TestBadCRCTruncatesAtFirstBadRecord(t *testing.T) {
	s, path := openTemp(t, Options{})
	s.Enqueue(item("ws:a", "#c", "one"))
	s.Close()
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	// complete line, wrong crc; a valid-looking record after it
	// must also go (nothing past corruption is trustworthy)
	f.WriteString("{\"crc\":\"00000000\",\"data\":{\"v\":1,\"op\":\"ack\",\"id\":\"ws:a\"}}\n")
	f.Close()
	s2, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if len(s2.Pending()) != 1 {
		t.Fatalf("bad-crc ack was applied: %+v", s2.Pending())
	}
}

func TestOverflowRefusesNeverDrops(t *testing.T) {
	s, _ := openTemp(t, Options{MaxPending: 2})
	defer s.Close()
	s.Enqueue(item("ws:a", "#c", "one"))
	s.Enqueue(item("ws:b", "#c", "two"))
	if _, err := s.Enqueue(item("ws:c", "#c", "three")); !errors.Is(err, ErrFull) {
		t.Fatalf("overflow err = %v", err)
	}
	if len(s.Pending()) != 2 || s.Pending()[0].ID != "ws:a" {
		t.Fatalf("overflow dropped oldest: %+v", s.Pending())
	}
	// dedupe check precedes cap: a duplicate at cap is a
	// duplicate, not a refusal
	if res, err := s.Enqueue(item("ws:a", "#c", "one")); err != nil || res != DuplicatePending {
		t.Fatalf("dup at cap: %v %v", res, err)
	}
	s.Ack("ws:a")
	if res, err := s.Enqueue(item("ws:c", "#c", "three")); err != nil || res != Added {
		t.Fatalf("enqueue after ack freed slot: %v %v", res, err)
	}
}

func TestMarkReadPersists(t *testing.T) {
	s, path := openTemp(t, Options{})
	if err := s.MarkRead("", "irc:srv:#c", "ev-9"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRead("", "irc:srv:#c", "ev-12"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRead("", "irc:srv:#d", "ev-3"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	mr := s2.MarkReads("")
	if mr["irc:srv:#c"] != "ev-12" || mr["irc:srv:#d"] != "ev-3" || len(mr) != 2 {
		t.Fatalf("mark reads = %v", mr)
	}
}

func TestCompactionKeepsLiveState(t *testing.T) {
	s, path := openTemp(t, Options{CompactBytes: 1}) // compact eagerly
	for i := 0; i < 20; i++ {
		id := "ws:m" + string(rune('a'+i))
		s.Enqueue(item(id, "#c", strings.Repeat("x", 50)))
		s.Ack(id)
	}
	s.Enqueue(item("ws:live", "#c", "still here"))
	s.MarkRead("", "irc:srv:#c", "ev-1")
	s.Close()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// 41 records uncompacted would be several kb; snapshot is small
	if info.Size() > 4096 {
		t.Fatalf("journal not compacted: %d bytes", info.Size())
	}
	s2, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if len(s2.Pending()) != 1 || s2.Pending()[0].ID != "ws:live" {
		t.Fatalf("pending after compaction = %+v", s2.Pending())
	}
	if s2.MarkReads("")["irc:srv:#c"] != "ev-1" {
		t.Fatalf("marker lost in compaction: %v", s2.MarkReads(""))
	}
	// recent tombstones survive compaction
	if res, _ := s2.Enqueue(item("ws:mt", "#c", "x")); res != DuplicateAcked {
		t.Fatalf("tombstone lost in compaction: %v", res)
	}
}

func TestJournalFilePermissions(t *testing.T) {
	s, path := openTemp(t, Options{})
	s.Enqueue(item("ws:a", "#c", "one"))
	s.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("journal perms = %o, want 600", info.Mode().Perm())
	}
}

func TestAckUnknownIDIsNoop(t *testing.T) {
	s, _ := openTemp(t, Options{})
	defer s.Close()
	if err := s.Ack("ws:never-seen"); err != nil {
		t.Fatal(err)
	}
	if len(s.Pending()) != 0 {
		t.Fatal("phantom pending")
	}
}

// f27: read markers are per-user; pre-f27 journal records
// (conversation irc:<server>:<channel>, no user) migrate to the
// default account under the final id shape, no loss.
func TestMarkReadPerUserAndLegacyMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.ndjson")
	opts := Options{DefaultUser: "oz", DefaultServer: "ircd.chat"}
	s, err := Open(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	// simulate a pre-f27 record by writing through the legacy
	// shape: user "" + old conversation id
	if err := s.MarkRead("", "irc:ircd.chat:#tcpdirect", "ev-old"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRead("tacitus", "irc:tacitus:ircd.chat:#tcpdirect", "ev-t"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRead("oz", "irc:oz:ircd.chat:#tcpdirect", "ev-new"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := Open(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if got := s2.MarkReads("oz")["irc:oz:ircd.chat:#tcpdirect"]; got != "ev-new" {
		t.Fatalf("oz marker = %q, want ev-new (legacy migrated then overwritten)", got)
	}
	if got := s2.MarkReads("tacitus")["irc:tacitus:ircd.chat:#tcpdirect"]; got != "ev-t" {
		t.Fatalf("tacitus marker = %q", got)
	}
	if len(s2.MarkReads("oz")) != 1 || len(s2.MarkReads("tacitus")) != 1 {
		t.Fatalf("marker isolation wrong: oz=%v tacitus=%v",
			s2.MarkReads("oz"), s2.MarkReads("tacitus"))
	}
	all := s2.AllMarkReads()
	if all["oz"]["irc:oz:ircd.chat:#tcpdirect"] != "ev-new" ||
		all["tacitus"]["irc:tacitus:ircd.chat:#tcpdirect"] != "ev-t" {
		t.Fatalf("AllMarkReads wrong: %v", all)
	}
}

// f27: pending items carry user+server routing; legacy items
// without them default to default at read time via NormalizeItem.
func TestItemUserServerRouting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.ndjson")
	s, err := Open(path, Options{DefaultUser: "oz", DefaultServer: "ircd.chat"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Enqueue(Item{ID: "ws:t1", Source: "ws", User: "tacitus",
		Server: "ircd.chat", Channel: "#hardchats-test", Text: "hi", Kind: "privmsg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(Item{ID: "kv1", Source: "kv",
		Channel: "#tcpdirect", Text: "legacy", Kind: "privmsg"}); err != nil {
		t.Fatal(err)
	}
	pending := s.Pending()
	if pending[0].User != "tacitus" || pending[1].User != "oz" || pending[1].Server != "ircd.chat" {
		t.Fatalf("routing defaults wrong: %+v", pending)
	}
}
