package sentledger

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openTest(t *testing.T, maxBytes int64) (*Ledger, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sent-ledger")
	l, err := Open(dir, Options{MaxBytes: maxBytes})
	if err != nil {
		t.Fatal(err)
	}
	return l, dir
}

func TestAppendChainAndQuery(t *testing.T) {
	l, dir := openTest(t, 0)
	r1, err := l.Append(Record{User: "oz", Server: "ircd.chat",
		Channel: "#tcpdirect", Text: "hello there", Source: "ws",
		OutboxID: "ws:1", TS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := l.Append(Record{User: "oz", Server: "ircd.chat",
		Channel: "alice", Text: "dm text", Source: "command",
		OutboxID: "ws:2", TS: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Seq != 1 || r2.Seq != 2 || r2.PrevHash != r1.Hash || r1.Hash == "" {
		t.Fatalf("chain shape wrong: %+v %+v", r1, r2)
	}
	if r1.TextHash != TextHash("hello there") {
		t.Fatalf("text hash wrong: %s", r1.TextHash)
	}
	// per-user isolation: tacitus chain starts at 1, own file
	rt, err := l.Append(Record{User: "tacitus", Server: "ircd.chat",
		Channel: "#hardchats-test", Text: "hello there", Source: "api",
		OutboxID: "api:1", TS: 1500})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Seq != 1 || rt.PrevHash != "" {
		t.Fatalf("tacitus chain not independent: %+v", rt)
	}
	if err := l.Verify("oz"); err != nil {
		t.Fatal(err)
	}
	// query: exact text + channel + window
	rec, found, err := l.Query("oz", "#tcpdirect", "hello there", 0, 0)
	if err != nil || !found || rec.OutboxID != "ws:1" {
		t.Fatalf("query match: %+v found=%v err=%v", rec, found, err)
	}
	if _, found, _ := l.Query("oz", "#tcpdirect", "hello there", 1001, 0); found {
		t.Fatal("query outside window matched")
	}
	if _, found, _ := l.Query("oz", "#other", "hello there", 0, 0); found {
		t.Fatal("query wrong channel matched")
	}
	if _, found, _ := l.Query("oz", "#tcpdirect", "never said", 0, 0); found {
		t.Fatal("query unsent text matched")
	}
	// tacitus said the same text elsewhere; oz query must not see it
	if _, found, _ := l.Query("oz", "#hardchats-test", "hello there", 0, 0); found {
		t.Fatal("cross-user leak in query")
	}
	// perms
	info, err := os.Stat(filepath.Join(dir, "oz.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger file perm %o, want 600", info.Mode().Perm())
	}
	dinfo, _ := os.Stat(dir)
	if dinfo.Mode().Perm() != 0o700 {
		t.Fatalf("ledger dir perm %o, want 700", dinfo.Mode().Perm())
	}
}

func TestTamperBreaksChain(t *testing.T) {
	l, dir := openTest(t, 0)
	for _, text := range []string{"one", "two", "three"} {
		if _, err := l.Append(Record{User: "oz", Server: "s",
			Channel: "#c", Text: text, Source: "ws", TS: 1}); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "oz.ndjson")
	data, _ := os.ReadFile(path)
	data = []byte(strings.Replace(string(data), `"two"`, `"twe"`, 1))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Verify("oz"); !errors.Is(err, ErrChainBroken) {
		t.Fatalf("verify after tamper: %v, want ErrChainBroken", err)
	}
	if _, _, err := l.Query("oz", "#c", "one", 0, 0); !errors.Is(err, ErrChainBroken) {
		t.Fatalf("query on broken chain: %v, want ErrChainBroken", err)
	}
}

func TestRotationChainContinuity(t *testing.T) {
	l, dir := openTest(t, 400) // tiny: rotate often
	for i := 0; i < 10; i++ {
		if _, err := l.Append(Record{User: "oz", Server: "ircd.chat",
			Channel: "#tcpdirect", Text: strings.Repeat("x", 40),
			Source: "ws", TS: float64(1000 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) < 2 {
		t.Fatalf("expected rotated files, got %d", len(entries))
	}
	if err := l.Verify("oz"); err != nil {
		t.Fatalf("verify across rotation: %v", err)
	}
	// reopen: chain state recovered, next seq continues
	l2, err := Open(dir, Options{MaxBytes: 400})
	if err != nil {
		t.Fatal(err)
	}
	r, err := l2.Append(Record{User: "oz", Server: "ircd.chat",
		Channel: "#tcpdirect", Text: "after reopen", Source: "ws", TS: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if r.Seq != 11 {
		t.Fatalf("seq after reopen = %d, want 11", r.Seq)
	}
	if err := l2.Verify("oz"); err != nil {
		t.Fatal(err)
	}
	if _, found, err := l2.Query("oz", "#tcpdirect", "after reopen", 0, 0); err != nil || !found {
		t.Fatalf("query after reopen found=%v err=%v", found, err)
	}
}

func TestQueryUnknownUserEmpty(t *testing.T) {
	l, _ := openTest(t, 0)
	if _, found, err := l.Query("nobody", "#c", "x", 0, 0); err != nil || found {
		t.Fatalf("unknown user query found=%v err=%v", found, err)
	}
	if err := l.Verify("nobody"); err != nil {
		t.Fatal(err)
	}
}
