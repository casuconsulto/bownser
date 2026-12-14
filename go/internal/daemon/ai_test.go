// f8 /ai daemon handler, translated from
// tests/test_ai_command.py TestDaemonAiHandler, plus outbox
// integration, concurrency, and shutdown mid-chain. fakes only:
// no real bidipoqo jobs, no real irc.
package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ozmos343/bownser/go/internal/aicommand"
	"github.com/ozmos343/bownser/go/internal/apiclient"
	"github.com/ozmos343/bownser/go/internal/sendqueue"
)

type fakeAI struct {
	mu        sync.Mutex
	submits   [][2]string // channel, prompt
	polls     []string
	submitJob string
	submitErr error
	pollText  string
	pollErr   error
	// pollFn overrides pollText/pollErr when set
	pollFn func(ctx context.Context, jobID string) (string, error)
}

func (f *fakeAI) Submit(ctx context.Context, channel, prompt string) (string, error) {
	f.mu.Lock()
	f.submits = append(f.submits, [2]string{channel, prompt})
	f.mu.Unlock()
	return f.submitJob, f.submitErr
}

func (f *fakeAI) Poll(ctx context.Context, jobID string) (string, error) {
	f.mu.Lock()
	f.polls = append(f.polls, jobID)
	fn, text, err := f.pollFn, f.pollText, f.pollErr
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, jobID)
	}
	return text, err
}

func (f *fakeAI) submitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.submits)
}

func newAIDaemon(t *testing.T, ai *fakeAI) (*Daemon, *fakeAPI, *fakeAPI, *fakeIRC) {
	t.Helper()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	cfg := testConfig(t.TempDir())
	cfg.BidipoqoAPIBase = "https://mock.invalid/bidipoqo"
	cfg.BidipoqoSubmitToken = "mock-submit-token"
	d := New(Options{
		Config: cfg, API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
		AI:   ai,
		// python gap is 2s (asserted in TestAIPostGapDefault);
		// tests shrink it
		AIPostGap: 10 * time.Millisecond,
	})
	fake := &fakeIRC{}
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: fake.send, Delay: time.Millisecond,
		OnAck: d.handleAck, OnEcho: d.handleOutboundEcho,
		Logf: func(string, ...any) {},
	})
	d.sendQueue.Start()
	t.Cleanup(d.sendQueue.Stop)
	return d, api, outboxAPI, fake
}

func drainAI(t *testing.T, d *Daemon) {
	t.Helper()
	done := make(chan struct{})
	go func() { d.aiWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ai tasks did not drain")
	}
	// wait out send-queue pacing instead of a fixed sleep:
	// queue empty, then one pacing beat for the last send
	waitUntil(t, "send queue empty", func() bool {
		return d.sendQueue.PendingCount() == 0
	})
	time.Sleep(50 * time.Millisecond)
}

func ackedIDs(api *fakeAPI) []string {
	api.mu.Lock()
	defer api.mu.Unlock()
	var ids []string
	for _, batch := range api.acks {
		ids = append(ids, batch...)
	}
	return ids
}

func TestAIPostGapDefault(t *testing.T) {
	if aiPostGap != 2*time.Second {
		t.Fatalf("aiPostGap = %v, want 2s (AI_POST_GAP_SEC)", aiPostGap)
	}
}

func TestAISubmitAcksThenPollsAndPostsEchoGapAnswer(t *testing.T) {
	ai := &fakeAI{submitJob: "bp-1", pollText: "the answer -- tacitus"}
	d, api, _, fake := newAIDaemon(t, ai)
	d.markInFlight("m1")

	d.handleAICommand("m1", "#test_chan", "/ai hi there")
	// acked + out of in-flight right after submit, before the
	// poll task posts anything
	if ids := ackedIDs(api); len(ids) != 1 || ids[0] != "m1" {
		t.Fatalf("acks = %v", ids)
	}
	d.inFlightMu.Lock()
	_, still := d.inFlight["m1"]
	d.inFlightMu.Unlock()
	if still {
		t.Fatal("m1 still in-flight after submit ack")
	}
	drainAI(t, d)

	ai.mu.Lock()
	defer ai.mu.Unlock()
	if len(ai.submits) != 1 || ai.submits[0] != [2]string{"#test_chan", "hi there"} {
		t.Fatalf("submits = %v", ai.submits)
	}
	if len(ai.polls) != 1 || ai.polls[0] != "bp-1" {
		t.Fatalf("polls = %v", ai.polls)
	}
	lines := fake.all()
	want := []string{
		"PRIVMSG #test_chan :ai task: hi there",
		"PRIVMSG #test_chan :the answer -- tacitus", // tag exactly once
	}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q want %q", lines, want)
	}
}

func TestAIEmptyPromptConsumedSilentlyStillAcked(t *testing.T) {
	ai := &fakeAI{submitJob: "bp-1"}
	d, api, _, fake := newAIDaemon(t, ai)
	d.markInFlight("m2")
	d.handleAICommand("m2", "#test_chan", "/ai")
	drainAI(t, d)
	if ai.submitCount() != 0 {
		t.Fatal("empty prompt submitted")
	}
	if ids := ackedIDs(api); len(ids) != 1 || ids[0] != "m2" {
		t.Fatalf("acks = %v", ids)
	}
	if lines := fake.all(); len(lines) != 0 {
		t.Fatalf("lines = %q, want silence", lines)
	}
}

func TestAINoChannelAckedNotSubmitted(t *testing.T) {
	ai := &fakeAI{submitJob: "bp-1"}
	d, api, _, fake := newAIDaemon(t, ai)
	d.markInFlight("m2b")
	d.handleAICommand("m2b", "", "/ai hi")
	drainAI(t, d)
	if ai.submitCount() != 0 || len(fake.all()) != 0 {
		t.Fatal("no-channel /ai submitted or posted")
	}
	if ids := ackedIDs(api); len(ids) != 1 || ids[0] != "m2b" {
		t.Fatalf("acks = %v", ids)
	}
}

func TestAISubmitFailurePostsEchoGapFailureStillAcked(t *testing.T) {
	ai := &fakeAI{submitErr: errors.New("bidipoqo submit failed: HTTP 401")}
	d, api, _, fake := newAIDaemon(t, ai)
	d.markInFlight("m3")
	d.handleAICommand("m3", "#test_chan", "/ai hi")
	drainAI(t, d)
	if ids := ackedIDs(api); len(ids) != 1 || ids[0] != "m3" {
		t.Fatalf("acks = %v", ids)
	}
	lines := fake.all()
	if len(lines) != 2 || lines[0] != "PRIVMSG #test_chan :ai task: hi" ||
		!strings.Contains(lines[1], "couldn't submit that task") ||
		!strings.Contains(lines[1], "HTTP 401") ||
		!strings.HasSuffix(lines[1], " -- tacitus") {
		t.Fatalf("lines = %q", lines)
	}
}

func TestAIAckAndFailurePostEvenWhenSubmitRaises(t *testing.T) {
	ai := &fakeAI{submitErr: errors.New("boom")}
	d, api, _, fake := newAIDaemon(t, ai)
	d.markInFlight("m4")
	d.handleAICommand("m4", "#test_chan", "/ai hi")
	drainAI(t, d)
	if ids := ackedIDs(api); len(ids) != 1 || ids[0] != "m4" {
		t.Fatalf("acks = %v", ids)
	}
	lines := fake.all()
	if len(lines) != 2 || lines[0] != "PRIVMSG #test_chan :ai task: hi" ||
		!strings.Contains(lines[1], "couldn't submit that task") ||
		!strings.Contains(lines[1], "boom") {
		t.Fatalf("lines = %q", lines)
	}
	// an error already starting "couldn't" is not re-wrapped
	ai2 := &fakeAI{submitErr: errors.New("couldn't submit that task: nope")}
	d2, _, _, fake2 := newAIDaemon(t, ai2)
	d2.markInFlight("m4b")
	d2.handleAICommand("m4b", "#test_chan", "/ai hi")
	drainAI(t, d2)
	lines = fake2.all()
	if len(lines) != 2 ||
		strings.Count(lines[1], "couldn't submit that task") != 1 {
		t.Fatalf("lines = %q", lines)
	}
}

func TestAILongAnswerPostedAsCappedTaggedLines(t *testing.T) {
	ai := &fakeAI{submitJob: "bp-2",
		pollText: strings.TrimSpace(strings.Repeat("word ", 200))}
	d, _, _, fake := newAIDaemon(t, ai)
	d.markInFlight("m5")
	d.handleAICommand("m5", "#test_chan", "/ai long one")
	drainAI(t, d)
	lines := fake.all()
	if len(lines) <= 3 || lines[0] != "PRIVMSG #test_chan :ai task: long one" {
		t.Fatalf("lines = %q...", lines[:1])
	}
	if strings.HasSuffix(lines[0], " -- tacitus") {
		t.Fatal("echo line tagged")
	}
	for _, line := range lines[1:] {
		text := strings.TrimPrefix(line, "PRIVMSG #test_chan :")
		if len([]rune(text)) > aicommand.MaxAnswerLine ||
			!strings.HasSuffix(text, " -- tacitus") ||
			strings.Contains(text, "-- tacitus -- tacitus") {
			t.Fatalf("answer line wrong: %q", text)
		}
	}
}

func TestAIOutboxIntegration(t *testing.T) {
	ai := &fakeAI{submitJob: "bp-9", pollText: "done deal"}
	d, api, outboxAPI, fake := newAIDaemon(t, ai)
	outboxAPI.outboxOnce = true
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "ai-1", Channel: "#test_chan", Text: "/ai do a thing", Kind: "message"},
		{ID: "chat-1", Channel: "#test_chan", Text: "/aix not a command", Kind: "message"},
		{ID: "raw-1", Channel: "#test_chan", Text: "/ai raw verbatim", Kind: "raw"},
		{ID: "act-1", Channel: "#test_chan", Text: "/ai action kind", Kind: "action"},
	}
	d.connectedFn = func() bool { return true }
	d.outboxCycle(context.Background(), 0.05, 0.05)
	drainAI(t, d)
	waitUntil(t, "all acks", func() bool { return len(ackedIDs(api)) >= 4 })

	if ai.submitCount() != 1 {
		t.Fatalf("submits = %d, want 1 (only message-kind /ai)", ai.submitCount())
	}
	lines := fake.all()
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"PRIVMSG #test_chan :ai task: do a thing",
		"PRIVMSG #test_chan :done deal -- tacitus",
		"PRIVMSG #test_chan :/aix not a command",
		"/ai raw verbatim",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %q", want, lines)
		}
	}
	if strings.Contains(joined, "PRIVMSG #test_chan :/ai do a thing") {
		t.Fatalf("/ai prompt reached irc as chat: %q", lines)
	}
}

func TestAIConcurrentInFlight(t *testing.T) {
	release := map[string]chan struct{}{
		"bp-a": make(chan struct{}), "bp-b": make(chan struct{}),
	}
	ai := &fakeAI{pollFn: func(ctx context.Context, jobID string) (string, error) {
		select {
		case <-release[jobID]:
			return "answer for " + jobID, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
	// distinct job per submit
	var mu sync.Mutex
	jobs := []string{"bp-a", "bp-b"}
	ai.submitJob = ""
	d, api, _, fake := newAIDaemon(t, ai)
	// wrap submit to hand out distinct jobs
	d.ai = &submitSeqAI{fakeAI: ai, mu: &mu, jobs: &jobs}

	d.markInFlight("ma")
	d.markInFlight("mb")
	d.handleAICommand("ma", "#chan_a", "/ai first")
	d.handleAICommand("mb", "#chan_b", "/ai second")
	// both submitted + acked while both polls still blocked
	if ids := ackedIDs(api); len(ids) != 2 {
		t.Fatalf("acks = %v, want both before either settles", ids)
	}
	waitUntil(t, "both polling", func() bool {
		ai.mu.Lock()
		defer ai.mu.Unlock()
		return len(ai.polls) == 2
	})
	// settle in reverse order; each answer lands in its channel
	close(release["bp-b"])
	close(release["bp-a"])
	drainAI(t, d)
	joined := strings.Join(fake.all(), "\n")
	for _, want := range []string{
		"PRIVMSG #chan_a :ai task: first",
		"PRIVMSG #chan_a :answer for bp-a -- tacitus",
		"PRIVMSG #chan_b :ai task: second",
		"PRIVMSG #chan_b :answer for bp-b -- tacitus",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %q", want, fake.all())
		}
	}
}

type submitSeqAI struct {
	*fakeAI
	mu   *sync.Mutex
	jobs *[]string
}

func (s *submitSeqAI) Submit(ctx context.Context, channel, prompt string) (string, error) {
	s.fakeAI.mu.Lock()
	s.fakeAI.submits = append(s.fakeAI.submits, [2]string{channel, prompt})
	s.fakeAI.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	job := (*s.jobs)[0]
	*s.jobs = (*s.jobs)[1:]
	return job, nil
}

func TestAIShutdownMidChainPostsNothing(t *testing.T) {
	ai := &fakeAI{submitJob: "bp-slow", pollFn: func(
		ctx context.Context, jobID string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}}
	d, _, _, fake := newAIDaemon(t, ai)
	d.Start()
	d.markInFlight("ms")
	d.handleAICommand("ms", "#test_chan", "/ai slow one")
	waitUntil(t, "polling", func() bool {
		ai.mu.Lock()
		defer ai.mu.Unlock()
		return len(ai.polls) == 1
	})
	stopped := make(chan struct{})
	go func() { d.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop hung on in-flight /ai poll")
	}
	// python cancels the poll task: no echo, no answer, ever
	time.Sleep(50 * time.Millisecond)
	if lines := fake.all(); len(lines) != 0 {
		t.Fatalf("posted during shutdown: %q", lines)
	}
}

func TestAIEchoBeforeAnswerGap(t *testing.T) {
	ai := &fakeAI{submitJob: "bp-1", pollText: "instant"}
	d, _, _, fake := newAIDaemon(t, ai)
	d.opts.AIPostGap = 150 * time.Millisecond
	d.markInFlight("mg")
	d.handleAICommand("mg", "#test_chan", "/ai hi")
	waitUntil(t, "echo", func() bool { return len(fake.all()) == 1 })
	// answer must wait out the gap after the echo
	time.Sleep(50 * time.Millisecond)
	if lines := fake.all(); len(lines) != 1 {
		t.Fatalf("answer beat the gap: %q", lines)
	}
	drainAI(t, d)
	if lines := fake.all(); len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
}
