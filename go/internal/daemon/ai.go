package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/ozmos343/bownser/go/internal/aicommand"
	"github.com/ozmos343/bownser/go/internal/sendqueue"
)

// aiPostGap is AI_POST_GAP_SEC: pause between the "ai task: ..."
// echo line and the answer lines, so the echo lands (and reads)
// before the result follows it.
const aiPostGap = 2 * time.Second

// AIHandler is the bidipoqo surface the /ai command uses. the
// real implementation is aicommand.Client; tests inject fakes.
type AIHandler interface {
	Submit(ctx context.Context, channel, prompt string) (string, error)
	Poll(ctx context.Context, jobID string) (string, error)
}

// spawnAI tracks one /ai goroutine (submit phase or poll/post)
// so shutdown can cancel and await them, python's _ai_tasks.
// returns false once shutdown has begun; the work is dropped,
// as a cancelled python task would be.
func (d *Daemon) spawnAI(fn func(ctx context.Context)) bool {
	d.aiMu.Lock()
	if d.aiStopped {
		d.aiMu.Unlock()
		return false
	}
	d.aiWG.Add(1)
	d.aiMu.Unlock()
	go func() {
		defer d.aiWG.Done()
		fn(d.aiCtx)
	}()
	return true
}

// stopAI cancels in-flight /ai work and waits for it: shutdown
// does not wait out a poll (python cancels _ai_tasks the same
// way). a poll cancelled mid-chain posts nothing -- no echo, no
// answer. python leaves the submit-phase task untracked; go
// tracks it too, cancelled via the same ctx, ack still attempted.
func (d *Daemon) stopAI() {
	d.aiMu.Lock()
	d.aiStopped = true
	d.aiMu.Unlock()
	if d.aiCancel != nil {
		d.aiCancel()
	}
	d.aiWG.Wait()
}

// handleAICommand is _handle_ai_command: submit, ack, poll+post
// separately. the prompt never reaches irc as chat. the outbox
// item is acked right after submit, not held for the poll. a
// failed submit is reported in-channel the same way (echo, gap,
// failure line) instead of silence. a bare /ai is consumed
// silently and logged. runs in its own goroutine (spawnAI), so
// a slow submit blocks neither the outbox loop nor other /ai
// commands; there is no concurrency cap, as python.
func (d *Daemon) handleAICommand(mid, channel, text string) {
	prompt, _ := aicommand.Parse(text)
	var jobID string
	var submitErr error
	switch {
	case prompt == "":
		d.logf("ai: empty /ai prompt in %s, consumed silently", channel)
	case channel == "":
		d.logf("ai: /ai with no channel, not submitting")
	default:
		jobID, submitErr = d.ai.Submit(d.aiCtx, channel, prompt)
		if jobID != "" {
			d.logf("ai: submitted /ai from %s as bidipoqo job %s",
				channel, jobID)
		} else {
			d.logf("ai: submit failed for %s: %v", channel, submitErr)
		}
	}
	// ack right after submit, whatever happened; handleAck
	// clears in-flight even when the ack itself fails
	d.handleAck([]string{mid})

	if prompt == "" || channel == "" {
		return
	}
	if jobID != "" {
		if !d.spawnAI(func(ctx context.Context) {
			d.pollAndPostAI(ctx, channel, prompt, jobID)
		}) {
			d.logf("ai: shutdown before poll of job %s, dropping", jobID)
		}
		return
	}
	if submitErr != nil {
		failure := submitErr.Error()
		if !strings.HasPrefix(strings.ToLower(failure), "couldn't") {
			failure = "couldn't submit that task (" + failure + ")"
		}
		d.spawnAI(func(ctx context.Context) {
			d.postAIResult(ctx, channel, prompt, failure)
		})
	}
}

// pollAndPostAI is _poll_and_post_ai.
func (d *Daemon) pollAndPostAI(ctx context.Context, channel, prompt, jobID string) {
	answer, err := d.ai.Poll(ctx, jobID)
	if err != nil {
		if ctx.Err() != nil {
			return // shutdown mid-chain: post nothing
		}
		d.logf("ai: polling job %s failed: %v", jobID, err)
		answer = "couldn't check on that task: " + err.Error()
	}
	d.postAIResult(ctx, channel, prompt, answer)
}

// postAIResult is _post_ai_result: "ai task: <prompt>" (untagged,
// oz's own query), the gap, then the answer/failure lines
// (tagged, never doubled). fresh messages, id "" so the queue
// never acks a phantom id, like /np. cancellation during the
// gap leaves the echo posted and drops the answer, as python.
func (d *Daemon) postAIResult(ctx context.Context, channel, prompt, answer string) {
	d.sendQueue.Enqueue(sendqueue.Message{
		ID: "", Channel: channel,
		Text: aicommand.EchoLine(prompt), Kind: "privmsg", Source: "command",
	})
	gap := d.opts.AIPostGap
	if gap <= 0 {
		gap = aiPostGap
	}
	timer := time.NewTimer(gap)
	select {
	case <-ctx.Done():
		timer.Stop()
		return
	case <-timer.C:
	}
	lines := aicommand.SplitAnswerLines(answer)
	if len(lines) == 0 {
		lines = []string{aicommand.TaggedLine(
			"that task came back with no answer")}
	}
	for _, line := range lines {
		d.sendQueue.Enqueue(sendqueue.Message{
			ID: "", Channel: channel, Text: line, Kind: "privmsg", Source: "command",
		})
	}
	d.logf("ai: posted result to %s (%d line(s))", channel, len(lines))
}
