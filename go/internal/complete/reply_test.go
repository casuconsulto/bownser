package complete

// f34 slice 2: whole-reply suggestion. synthetic corpus/context only.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type replyFakeModel struct {
	reply     string
	err       error
	delay     time.Duration
	got       string
	gotTokens int
	calls     int
}

func (f *replyFakeModel) Complete(ctx context.Context, user, prompt string) (string, error) {
	return f.CompleteTokens(ctx, user, prompt, 0)
}

func (f *replyFakeModel) CompleteTokens(ctx context.Context, user, prompt string, maxTokens int) (string, error) {
	f.got = prompt
	f.gotTokens = maxTokens
	f.calls++
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return f.reply, f.err
}

func replyService(t *testing.T, model Model) *Service {
	t.Helper()
	svc, err := NewService(Options{
		Dir: t.TempDir(), Model: model,
		Timeout: 50 * time.Millisecond, ReplyTimeout: 300 * time.Millisecond,
		Sources: map[string]UserSources{
			"alice": {Archives: []ArchiveSource{{Dir: t.TempDir(), Nick: "alice-nick"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetCorpus("alice", []string{
		"yeah the synth patch finally works, filter resonance is the trick",
		"coffee first then we can talk about it",
		"that makes sense to me honestly",
	})
	return svc
}

var replyCtx = []ContextMessage{
	{Nick: "bob", Text: "did the synth patch ever work"},
	{Nick: "alice-nick", Text: "not yet, still fighting it", Own: true},
	{Nick: "bob", Text: "what was wrong with it in the end"},
}

func TestReplyDefaultOffKillAndNoContext(t *testing.T) {
	fm := &replyFakeModel{reply: "yeah it works now"}
	svc := replyService(t, fm)
	if res := svc.Reply(context.Background(), "alice", "", "", replyCtx); res.Reason != "disabled" || res.Completion != "" {
		t.Fatalf("default-off reply = %+v", res)
	}
	_ = svc.SetEnabled("alice", true)
	if res := svc.Reply(context.Background(), "alice", "", "", nil); res.Reason != "no_context" || res.Completion != "" {
		t.Fatalf("no-context reply = %+v", res)
	}
	// only own messages: nothing to reply to
	own := []ContextMessage{{Nick: "alice-nick", Text: "talking to myself here", Own: true}}
	if res := svc.Reply(context.Background(), "alice", "", "", own); res.Reason != "no_context" {
		t.Fatalf("own-only reply = %+v", res)
	}
	if fm.calls != 0 {
		t.Fatalf("model called %d times on refused replies", fm.calls)
	}

	kill, err := NewService(Options{Dir: t.TempDir(), Model: fm, KillSwitch: true})
	if err != nil {
		t.Fatal(err)
	}
	kill.SetCorpus("alice", []string{"yeah that makes sense"})
	_ = kill.SetEnabled("alice", true)
	if res := kill.Reply(context.Background(), "alice", "", "", replyCtx); res.Reason != "kill_switch" {
		t.Fatalf("kill-switch reply = %+v", res)
	}
}

func TestReplyPromptContextRetrievalAndWholeReply(t *testing.T) {
	fm := &replyFakeModel{reply: "yeah it finally works, filter resonance was the whole trick"}
	svc := replyService(t, fm)
	_ = svc.SetEnabled("alice", true)
	res := svc.Reply(context.Background(), "alice", "", "synth patches and filters", replyCtx)
	if res.Source != "model" || res.Completion != fm.reply {
		t.Fatalf("reply = %+v", res)
	}
	// prompt carries the conversation, own lines marked, and a
	// retrieved own message as a voice example
	for _, want := range []string{
		"bob: did the synth patch ever work",
		"you: not yet, still fighting it",
		"bob: what was wrong with it in the end",
		"filter resonance is the trick",
		"synth patches and filters",
		"do not repeat an example verbatim",
	} {
		if !strings.Contains(fm.got, want) {
			t.Fatalf("reply prompt missing %q:\n%s", want, fm.got)
		}
	}
	// whole reply needs a bigger token budget than the 16-token ghost
	if fm.gotTokens < 48 {
		t.Fatalf("reply max_tokens = %d, want >= 48", fm.gotTokens)
	}
}

func TestReplySeedPrefixKept(t *testing.T) {
	fm := &replyFakeModel{reply: "it finally works honestly"}
	svc := replyService(t, fm)
	_ = svc.SetEnabled("alice", true)
	res := svc.Reply(context.Background(), "alice", "yeah ", "", replyCtx)
	if !strings.HasPrefix(res.Completion, "yeah ") {
		t.Fatalf("seeded reply = %q, want seed kept", res.Completion)
	}
	if !strings.Contains(fm.got, "yeah") {
		t.Fatalf("prompt missing seed:\n%s", fm.got)
	}
}

func TestReplyTimeoutAndDownAreEmptyNoRetrievalFallback(t *testing.T) {
	slow := &replyFakeModel{reply: "yeah it works", delay: 2 * time.Second}
	svc := replyService(t, slow)
	_ = svc.SetEnabled("alice", true)
	start := time.Now()
	res := svc.Reply(context.Background(), "alice", "", "", replyCtx)
	if time.Since(start) > time.Second {
		t.Fatalf("reply timeout cap not honored: %v", time.Since(start))
	}
	// a verbatim past message is not a whole reply to this
	// conversation: timeout/down is empty, never retrieval
	if res.Completion != "" || res.Source != "none" {
		t.Fatalf("timeout reply = %+v, want empty none", res)
	}

	down := replyService(t, &replyFakeModel{err: errors.New("down")})
	_ = down.SetEnabled("alice", true)
	if res := down.Reply(context.Background(), "alice", "", "", replyCtx); res.Completion != "" || res.Source != "none" {
		t.Fatalf("down reply = %+v, want empty none", res)
	}

	// no model at all: empty, not an error
	none := replyService(t, nil)
	_ = none.SetEnabled("alice", true)
	if res := none.Reply(context.Background(), "alice", "", "", replyCtx); res.Completion != "" || res.Source != "none" {
		t.Fatalf("no-model reply = %+v", res)
	}
}

func TestReplyRateCapStricterThanInline(t *testing.T) {
	fm := &replyFakeModel{reply: "yeah it works now"}
	svc := replyService(t, fm)
	svc.replyRatePerMinute = 2
	_ = svc.SetEnabled("alice", true)
	for i := 0; i < 2; i++ {
		if r := svc.Reply(context.Background(), "alice", "", "", replyCtx); r.Reason == "rate_limited" {
			t.Fatalf("reply %d rate limited early", i)
		}
	}
	if r := svc.Reply(context.Background(), "alice", "", "", replyCtx); r.Reason != "rate_limited" {
		t.Fatalf("3rd reply = %+v, want rate_limited", r)
	}
	// inline still has its own (shared typing) budget headroom
	if r := svc.Complete(context.Background(), "alice", "yeah that makes"); r.Reason == "rate_limited" {
		t.Fatal("inline rate limited by reply cap")
	}
}

func TestTrimReply(t *testing.T) {
	cases := []struct{ raw, seed, want string }{
		{"yeah it works now", "", "yeah it works now"},
		{"\"yeah it works now\"\nsecond line", "", "yeah it works now"},
		{"you: yeah it works now", "", "yeah it works now"},
		{"reply: yeah it works now", "", "yeah it works now"},
		{"  yeah   it works  ", "", "yeah it works"},
		{"", "", ""},
		{"yeah it works", "yeah ", "yeah it works"},
		{"it works", "yeah ", "yeah it works"},
	}
	for _, c := range cases {
		if got := TrimReply(c.raw, c.seed); got != c.want {
			t.Errorf("TrimReply(%q, %q) = %q, want %q", c.raw, c.seed, got, c.want)
		}
	}
	// paste-length model output is capped to one chat message
	long := strings.Repeat("word ", 100)
	if got := TrimReply(long, ""); len(got) > 320 || len(strings.Fields(got)) > 48 {
		t.Fatalf("long reply not capped: %d chars %d words", len(got), len(strings.Fields(got)))
	}
}

func TestHarnessHTTPTimeoutAboveReplyCap(t *testing.T) {
	// the http client timeout is a hang backstop; the context cap
	// (6s reply default) must fire first, never the client
	if harnessHTTPTimeout <= 6*time.Second {
		t.Fatalf("harnessHTTPTimeout = %v, must exceed the 6s reply cap", harnessHTTPTimeout)
	}
}

func TestOwnNicksFromSources(t *testing.T) {
	svc := replyService(t, &replyFakeModel{reply: "x"})
	nicks := svc.OwnNicks("alice")
	if len(nicks) != 1 || nicks[0] != "alice-nick" {
		t.Fatalf("OwnNicks = %v", nicks)
	}
	if got := svc.OwnNicks("nobody"); len(got) != 0 {
		t.Fatalf("OwnNicks(nobody) = %v", got)
	}
}
