package complete

// f34 slice 1 tests. synthetic corpus only — never real messages.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKeepMessageExclusions(t *testing.T) {
	keep := []string{
		"yeah that makes sense to me",
		"lol ok",
		"check this out https://example.com/x it rules",
		"i was thinking about the synth patch again",
	}
	drop := []string{
		"",
		"x",
		"/join #chan",
		"/me waves",
		"!np",
		".seen bob",
		"https://example.com/only-a-url",
		"https://a.example https://b.example",
		"> quoted line from someone else",
		"████████████████████",
		strings.Repeat("word ", 80), // paste-length
		"a",
	}
	for _, s := range keep {
		if !KeepMessage(s) {
			t.Errorf("KeepMessage(%q) = false, want keep", s)
		}
	}
	for _, s := range drop {
		if KeepMessage(s) {
			t.Errorf("KeepMessage(%q) = true, want drop", s)
		}
	}
}

func TestExtractCorpusOwnOnlyDedupe(t *testing.T) {
	dir := t.TempDir()
	arch := filepath.Join(dir, "arch")
	if err := os.MkdirAll(arch, 0o755); err != nil {
		t.Fatal(err)
	}
	rows := []map[string]any{
		{"type": "privmsg", "nick": "alice", "channel": "#c", "text": "the synth patch finally works"},
		{"type": "privmsg", "nick": "bob", "channel": "#c", "text": "someone else talking here"},
		{"type": "privmsg", "nick": "Alice", "channel": "#c", "text": "the synth patch finally works"}, // dupe, case nick
		{"type": "privmsg", "nick": "alice", "channel": "#c", "text": "/join #elsewhere"},
		{"type": "join", "nick": "alice", "channel": "#c", "text": ""},
		{"type": "privmsg", "nick": "alice", "channel": "#c", "text": "art block line", "is_art": true},
		{"type": "action", "nick": "alice", "channel": "#c", "text": "waves at the synth"},
		{"type": "notice", "nick": "alice", "channel": "#c", "text": "notice text not voice"},
	}
	var sb strings.Builder
	for _, r := range rows {
		b, _ := json.Marshal(r)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(arch, "irc-2026-12-01.ndjson"),
		[]byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(dir, "alice.ndjson")
	led := `{"seq":1,"user":"alice","channel":"#c","text":"ledger only message here"}` + "\n" +
		`{"seq":2,"user":"alice","channel":"#c","text":"the synth patch finally works"}` + "\n"
	if err := os.WriteFile(ledger, []byte(led), 0o600); err != nil {
		t.Fatal(err)
	}
	got := ExtractCorpus([]ArchiveSource{{Dir: arch, Nick: "alice"}}, ledger, 100)
	want := []string{
		"the synth patch finally works",
		"waves at the synth",
		"ledger only message here",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("corpus = %q, want %q", got, want)
	}
}

func TestExtractCorpusCapKeepsNewest(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "alice.ndjson")
	var sb strings.Builder
	for i := 0; i < 10; i++ {
		b, _ := json.Marshal(map[string]any{
			"user": "alice", "text": "message number " + string(rune('a'+i)) + " here"})
		sb.Write(b)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(ledger, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	got := ExtractCorpus(nil, ledger, 3)
	if len(got) != 3 || !strings.Contains(got[2], "number j") {
		t.Fatalf("capped corpus = %q", got)
	}
}

func TestRetrievalRanksSimilarFirst(t *testing.T) {
	docs := []string{
		"the synth patch finally works and sounds huge",
		"coffee first then we can talk about it",
		"that synth patch needs more filter resonance",
		"the bus was late again this morning",
		"filter resonance on the synth is the whole trick",
	}
	ix := BuildIndex(docs)
	hits := ix.Search("the synth patch", 3)
	if len(hits) == 0 || hits[0].Text != docs[0] {
		t.Fatalf("top hit = %+v, want %q first", hits, docs[0])
	}
	for _, h := range hits {
		if h.Text == docs[1] || h.Text == docs[3] {
			t.Fatalf("unrelated doc in hits: %+v", hits)
		}
	}
	if got := ix.Search("zzzqqq nonexistent", 3); len(got) != 0 {
		t.Fatalf("no-overlap search = %+v, want empty", got)
	}
}

func TestExactContinuation(t *testing.T) {
	docs := []string{
		"yeah that makes sense to me honestly",
		"yeah that is a different thing entirely",
	}
	ix := BuildIndex(docs)
	cont, ok := ix.Continuation("yeah that makes")
	if !ok || cont != " sense to me honestly" {
		t.Fatalf("Continuation = %q %v", cont, ok)
	}
	if _, ok := ix.Continuation("nothing like this"); ok {
		t.Fatal("Continuation matched unrelated prefix")
	}
}

func TestTrimCompletionConfidenceGate(t *testing.T) {
	retrieved := []Hit{{Text: "yeah that makes sense to me honestly"}}
	// short completion: whole thing
	if got := TrimCompletion(" sense", "yeah that makes", retrieved); got != " sense" {
		t.Fatalf("short trim = %q", got)
	}
	// long + agreement with retrieval: whole thing
	if got := TrimCompletion(" sense to me honestly", "yeah that makes", retrieved); got != " sense to me honestly" {
		t.Fatalf("agreement trim = %q", got)
	}
	// long, no agreement: first word only
	got := TrimCompletion(" banana hammock forever and ever amen", "yeah that", retrieved)
	if got != " banana" {
		t.Fatalf("low-confidence trim = %q, want first word", got)
	}
	// model echoed the prefix: strip it
	if got := TrimCompletion("yeah that makes sense", "yeah that makes", retrieved); got != " sense" {
		t.Fatalf("echo trim = %q", got)
	}
	// quotes/newlines stripped, first line only
	if got := TrimCompletion("\" sense\"\nmore text", "yeah that makes", retrieved); got != " sense" {
		t.Fatalf("quote trim = %q", got)
	}
}

type fakeModel struct {
	reply string
	err   error
	delay time.Duration
	got   string // prompt seen
}

func (f *fakeModel) Complete(ctx context.Context, user, prompt string) (string, error) {
	f.got = prompt
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return f.reply, f.err
}

func testService(t *testing.T, model Model) *Service {
	t.Helper()
	dir := t.TempDir()
	svc, err := NewService(Options{
		Dir: dir, Model: model, Timeout: 100 * time.Millisecond,
		Sources: map[string]UserSources{
			"alice": {LedgerPath: filepath.Join(dir, "nope.ndjson")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetCorpus("alice", []string{
		"yeah that makes sense to me honestly",
		"the synth patch finally works",
	})
	return svc
}

func TestServiceDefaultOffThenOptIn(t *testing.T) {
	svc := testService(t, &fakeModel{reply: " sense"})
	res := svc.Complete(context.Background(), "alice", "yeah that makes")
	if res.Completion != "" || res.Source != "none" || res.Reason != "disabled" {
		t.Fatalf("default-off result = %+v", res)
	}
	if err := svc.SetEnabled("alice", true); err != nil {
		t.Fatal(err)
	}
	res = svc.Complete(context.Background(), "alice", "yeah that makes")
	if res.Completion != " sense" || res.Source != "model" {
		t.Fatalf("opted-in result = %+v", res)
	}
	// prefs persist across service instances on the same dir
	svc2, err := NewService(Options{Dir: svc.dir, Model: &fakeModel{reply: " sense"}})
	if err != nil {
		t.Fatal(err)
	}
	if !svc2.Enabled("alice") {
		t.Fatal("opt-in did not persist")
	}
	if svc2.Enabled("bob") {
		t.Fatal("bob enabled without opting in")
	}
	// corpus file is 0600
	info, err := os.Stat(filepath.Join(svc.dir, "alice.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("corpus perms = %o, want 600", info.Mode().Perm())
	}
}

func TestServiceTimeoutFallsBackToRetrieval(t *testing.T) {
	svc := testService(t, &fakeModel{reply: " sense", delay: time.Second})
	if err := svc.SetEnabled("alice", true); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res := svc.Complete(context.Background(), "alice", "yeah that makes")
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("timeout cap not honored: %v", time.Since(start))
	}
	if res.Source != "retrieval" || res.Completion != " sense to me honestly" {
		t.Fatalf("fallback result = %+v", res)
	}
}

func TestServiceModelDownNoRetrievalIsNone(t *testing.T) {
	svc := testService(t, &fakeModel{err: errors.New("down")})
	if err := svc.SetEnabled("alice", true); err != nil {
		t.Fatal(err)
	}
	res := svc.Complete(context.Background(), "alice", "completely novel prefix here")
	if res.Completion != "" || res.Source != "none" {
		t.Fatalf("down result = %+v", res)
	}
}

func TestServiceKillSwitch(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(Options{Dir: dir, Model: &fakeModel{reply: " sense"}, KillSwitch: true})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetCorpus("alice", []string{"yeah that makes sense"})
	_ = svc.SetEnabled("alice", true)
	res := svc.Complete(context.Background(), "alice", "yeah that makes")
	if res.Completion != "" || res.Reason != "kill_switch" {
		t.Fatalf("kill switch result = %+v", res)
	}
	if svc.Available() {
		t.Fatal("Available true under kill switch")
	}
}

func TestServiceRateCap(t *testing.T) {
	svc := testService(t, &fakeModel{reply: " sense"})
	svc.ratePerMinute = 3
	_ = svc.SetEnabled("alice", true)
	for i := 0; i < 3; i++ {
		if r := svc.Complete(context.Background(), "alice", "yeah that makes"); r.Reason == "rate_limited" {
			t.Fatalf("call %d rate limited early", i)
		}
	}
	if r := svc.Complete(context.Background(), "alice", "yeah that makes"); r.Reason != "rate_limited" {
		t.Fatalf("4th call = %+v, want rate_limited", r)
	}
	// other user unaffected
	_ = svc.SetEnabled("bob", true)
	svc.SetCorpus("bob", []string{"yeah that makes sense"})
	if r := svc.Complete(context.Background(), "bob", "yeah that makes"); r.Reason == "rate_limited" {
		t.Fatal("bob rate limited by alice's usage")
	}
}

func TestPromptCarriesRetrievedExamples(t *testing.T) {
	fm := &fakeModel{reply: " works"}
	svc := testService(t, fm)
	_ = svc.SetEnabled("alice", true)
	svc.Complete(context.Background(), "alice", "the synth patch finally")
	if !strings.Contains(fm.got, "the synth patch finally works") {
		t.Fatalf("prompt missing retrieved example:\n%s", fm.got)
	}
	if !strings.Contains(fm.got, "the synth patch finally") {
		t.Fatalf("prompt missing prefix:\n%s", fm.got)
	}
}

func TestAddOnSendDedupesAndFilters(t *testing.T) {
	svc := testService(t, &fakeModel{reply: " x"})
	before := svc.CorpusCount("alice")
	svc.Add("alice", "a brand new message from alice")
	svc.Add("alice", "a brand new message from alice")
	svc.Add("alice", "/join #nope")
	if got := svc.CorpusCount("alice"); got != before+1 {
		t.Fatalf("count = %d, want %d", got, before+1)
	}
}

func TestHarnessModelRejectsCloudNames(t *testing.T) {
	m := &HarnessModel{BaseURL: "http://127.0.0.1:1", ModelName: "openrouter/some-cloud-model"}
	if _, err := m.Complete(context.Background(), "alice", "hi"); err == nil {
		t.Fatal("cloud-namespaced model accepted")
	}
}
