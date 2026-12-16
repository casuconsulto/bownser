// package sendqueue is f7's outbound half: pacing, multiline
// splitting, crlf/null sanitization. ported from
// bouncer/send_queue.py.
package sendqueue

import (
	"log"
	"strings"
	"sync"
	"time"
)

// Message mirrors OutboundMessage.
type Message struct {
	ID      string
	Channel string
	Text    string
	Kind    string // privmsg, action, join, part, raw
	TS      *float64
	Extra   map[string]any
	// f33 ledger seam metadata: who sent it, on which server,
	// via which path (ws|kv|api|ui|command).
	User   string
	Server string
	Source string
}

// SanitizeAndSplit mirrors sanitize_and_split: split on cr/lf so
// embedded newlines can never inject a second protocol command,
// strip nulls and surrounding whitespace, skip empty lines.
func SanitizeAndSplit(text string) []string {
	if text == "" {
		return nil
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	var out []string
	for _, line := range strings.Split(normalized, "\n") {
		cleaned := strings.TrimSpace(strings.ReplaceAll(line, "\x00", ""))
		if cleaned != "" {
			out = append(out, cleaned)
		}
	}
	return out
}

// FormatIRCCommand mirrors format_irc_command. unknown kinds
// (including the ui's "message") fall through to privmsg.
func FormatIRCCommand(kind, channel, text string) []string {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = "privmsg"
	}
	channel = strings.TrimSpace(channel)

	switch kind {
	case "raw":
		return SanitizeAndSplit(text)
	case "join":
		target := channel
		if target == "" {
			target = text
		}
		var out []string
		for _, c := range strings.Split(target, ",") {
			if c = strings.TrimSpace(c); c != "" {
				out = append(out, "JOIN "+c)
			}
		}
		return out
	case "part":
		reason := strings.TrimSpace(text)
		if reason != "" {
			return []string{"PART " + channel + " :" + reason}
		}
		return []string{"PART " + channel}
	case "notice":
		var out []string
		for _, line := range SanitizeAndSplit(text) {
			out = append(out, "NOTICE "+channel+" :"+line)
		}
		return out
	case "action":
		var out []string
		for _, line := range SanitizeAndSplit(text) {
			out = append(out, "PRIVMSG "+channel+" :\x01ACTION "+line+"\x01")
		}
		return out
	default:
		var out []string
		for _, line := range SanitizeAndSplit(text) {
			out = append(out, "PRIVMSG "+channel+" :"+line)
		}
		return out
	}
}

type Options struct {
	Send  func(line string) error
	Delay time.Duration // pacing between lines; floor 1ms
	OnAck func(ids []string)
	// OnFail (f22): a line failed on the wire; message unacked.
	// daemon clears dispatched state so the persistent queue
	// redispatches when connected. nil = f7 behavior.
	OnFail func(msg Message)
	OnEcho func(msg Message, line string)
	// OnSent (f33): every line reached the wire; called before
	// OnAck, including derived messages with id "" (np/ai/
	// command-generated) that never ack. the sent-ledger writes
	// here — the outbox ack seam.
	OnSent func(msg Message)
	Logf   func(format string, args ...any)
}

type queued struct {
	msg   Message
	lines []string
}

// Queue is SendQueue: one worker goroutine, paced sends, ack only
// when every line of a message sent, echo per sent line.
type Queue struct {
	opts Options
	logf func(format string, args ...any)

	mu      sync.Mutex
	items   []queued
	running bool
	wake    chan struct{}
	done    chan struct{}
	stopped chan struct{}
}

func New(opts Options) *Queue {
	if opts.Delay < time.Millisecond {
		opts.Delay = time.Millisecond
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	return &Queue{
		opts:    opts,
		logf:    logf,
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

func (q *Queue) Start() {
	q.mu.Lock()
	if q.running {
		q.mu.Unlock()
		return
	}
	q.running = true
	// f29: restartable across kill-switch cycles. Stop waits for
	// the old worker, so recreating the channels here cannot race
	// it; a fresh done/stopped pair is what makes cycle two work.
	q.done = make(chan struct{})
	q.stopped = make(chan struct{})
	q.mu.Unlock()
	go q.worker()
	q.logf("SendQueue started with delay %.2fs", q.opts.Delay.Seconds())
}

// Stop cancels the worker without draining, as python's stop does:
// unsent messages stay unacked in the outbox and redeliver on the
// next start. that is the shutdown contract f10 relies on.
func (q *Queue) Stop() {
	q.mu.Lock()
	if !q.running {
		q.mu.Unlock()
		return
	}
	q.running = false
	q.mu.Unlock()
	close(q.done)
	<-q.stopped
	q.logf("SendQueue stopped")
}

func (q *Queue) Enqueue(msg Message) {
	lines := FormatIRCCommand(msg.Kind, msg.Channel, msg.Text)
	if len(lines) == 0 {
		if msg.ID != "" && q.opts.OnAck != nil {
			go q.opts.OnAck([]string{msg.ID})
		}
		return
	}
	q.mu.Lock()
	q.items = append(q.items, queued{msg: msg, lines: lines})
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *Queue) EnqueueMany(messages []Message) {
	for _, msg := range messages {
		q.Enqueue(msg)
	}
}

func (q *Queue) PendingCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

func (q *Queue) worker() {
	defer close(q.stopped)
	var lastSend time.Time
	for {
		q.mu.Lock()
		if len(q.items) == 0 {
			q.mu.Unlock()
			select {
			case <-q.done:
				return
			case <-q.wake:
				continue
			}
		}
		item := q.items[0]
		q.items = q.items[1:]
		q.mu.Unlock()

		if !q.process(item, &lastSend) {
			return // stopped mid-message; unacked, redelivers
		}
	}
}

// process sends one message's lines paced. returns false when stop
// interrupted it.
func (q *Queue) process(item queued, lastSend *time.Time) (completed bool) {
	sentOK := true
	for _, line := range item.lines {
		if !lastSend.IsZero() {
			if wait := q.opts.Delay - time.Since(*lastSend); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-q.done:
					timer.Stop()
					return false
				case <-timer.C:
				}
			}
		}
		select {
		case <-q.done:
			return false
		default:
		}
		if err := q.opts.Send(line); err != nil {
			q.logf("Failed to send line '%s': %v", line, err)
			sentOK = false
			break
		}
		*lastSend = time.Now()
		if q.opts.OnEcho != nil {
			q.safeEcho(item.msg, line)
		}
	}
	if sentOK && q.opts.OnSent != nil {
		q.safeSent(item.msg)
	}
	if sentOK && item.msg.ID != "" && q.opts.OnAck != nil {
		q.safeAck(item.msg.ID)
	}
	if !sentOK && item.msg.ID != "" && q.opts.OnFail != nil {
		q.safeFail(item.msg)
	}
	return true
}

func (q *Queue) safeSent(msg Message) {
	defer func() {
		if r := recover(); r != nil {
			q.logf("Sent handler error: %v", r)
		}
	}()
	q.opts.OnSent(msg)
}

func (q *Queue) safeEcho(msg Message, line string) {
	defer func() {
		if r := recover(); r != nil {
			q.logf("Echo handler error: %v", r)
		}
	}()
	q.opts.OnEcho(msg, line)
}

func (q *Queue) safeFail(msg Message) {
	defer func() {
		if r := recover(); r != nil {
			q.logf("Fail handler error: %v", r)
		}
	}()
	q.opts.OnFail(msg)
}

func (q *Queue) safeAck(id string) {
	defer func() {
		if r := recover(); r != nil {
			q.logf("Error triggering ack for %s: %v", id, r)
		}
	}()
	q.opts.OnAck([]string{id})
}
