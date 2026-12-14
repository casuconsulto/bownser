package daemon

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/ozmos343/bownser/go/internal/aicommand"
	"github.com/ozmos343/bownser/go/internal/irc"
	"github.com/ozmos343/bownser/go/internal/sendqueue"
)

// outbox poll cadence (dec 11 2026 latency fix): fast interval
// inside the activity window, ramp to the idle ceiling outside it,
// period-based so request time overlaps the interval.
const (
	outboxActivityWindowSec = 180.0
	outboxIdleMaxSec        = 2.5
	outboxIdleRampSec       = 0.4
)

// nextOutboxInterval mirrors next_outbox_interval. pure, seconds.
func nextOutboxInterval(now, lastActivity, idleInterval, fastInterval float64) float64 {
	if now-lastActivity <= outboxActivityWindowSec {
		return fastInterval
	}
	return math.Min(
		math.Max(fastInterval, outboxIdleMaxSec),
		math.Max(fastInterval, idleInterval)+outboxIdleRampSec,
	)
}

func (d *Daemon) initSendQueue() {
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send:   d.client.SendRaw,
		Delay:  time.Duration(d.cfg.IRCSendDelayMS) * time.Millisecond,
		OnAck:  d.handleAck,
		OnEcho: d.handleOutboundEcho,
		Logf:   d.logf,
	})
}

// handleAck is _handle_ack: ack to the api, clear in-flight either
// way (a failed ack must not wedge the message forever).
func (d *Daemon) handleAck(ids []string) {
	if len(ids) == 0 {
		return
	}
	success := d.api.Ack(ids)
	d.inFlightMu.Lock()
	for _, mid := range ids {
		delete(d.inFlight, mid)
	}
	d.inFlightMu.Unlock()
	if !success {
		d.logf("Ack failed for ids %v; will not block client", ids)
	}
}

// handleOutboundEcho is _handle_outbound_echo: synthesize the echo
// event (full message text, per sent line — python shape) into
// ndjson + ingest buffer, with own role prefix at send time.
func (d *Daemon) handleOutboundEcho(msg sendqueue.Message, line string) {
	d.touchActivity()
	now := float64(time.Now().UnixNano()) / 1e9
	echoType := "privmsg"
	if msg.Kind == "action" {
		echoType = "action"
	}
	d.stateMu.Lock()
	prefix := d.state.PrefixFor(msg.Channel, d.client.Nick())
	d.stateMu.Unlock()
	echo := &irc.Event{
		ID:      fmt.Sprintf("echo-%s-%d", msg.ID, int64(now*1000)),
		TS:      now,
		Type:    echoType,
		Channel: msg.Channel,
		Nick:    d.cfg.IRCNick,
		Target:  msg.Channel,
		Text:    msg.Text,
		Echo:    true,
		Prefix:  &prefix,
	}
	d.logNDJSON(echo)
	d.bufferMu.Lock()
	if len(d.buffer) >= d.bufferCap {
		d.buffer = d.buffer[1:]
	}
	d.buffer = append(d.buffer, echo)
	d.bufferMu.Unlock()
}

// handleNPCommand is _handle_np_command: fetch, send the line as a
// fresh message (id "" so the queue never acks a phantom), ack the
// command either way. silence when nothing playing.
func (d *Daemon) handleNPCommand(mid, channel, text string) {
	defer func() {
		if !d.api.Ack([]string{mid}) {
			d.logf("np: ack failed for %s", mid)
		}
		d.inFlightMu.Lock()
		delete(d.inFlight, mid)
		d.inFlightMu.Unlock()
	}()
	withLink, _ := parseNPCommand(text)
	fetch := d.opts.NowPlayingFetch
	if fetch == nil {
		fetch = fetchNowPlaying
	}
	data, err := fetch()
	if err != nil {
		d.logf("np: command failed: %v", err)
		return
	}
	if line := formatNP(data, withLink); line != "" {
		d.sendQueue.Enqueue(sendqueue.Message{
			ID: "", Channel: channel, Text: line, Kind: "privmsg",
		})
		d.logf("np: sent now-playing line to %s", channel)
	} else {
		d.logf("np: nothing playing, staying silent")
	}
}

// outboxLoop is _outbox_poll_loop.
func (d *Daemon) outboxLoop(ctx context.Context) {
	fastInterval := math.Max(0.1, float64(d.cfg.OutboxPollMS)/1000.0)
	idleInterval := fastInterval

	for ctx.Err() == nil {
		cycleStart := time.Now()
		idleInterval = d.outboxCycle(ctx, fastInterval, idleInterval)

		now := float64(time.Now().UnixNano()) / 1e9
		last := float64(d.lastActivity().UnixNano()) / 1e9
		interval := nextOutboxInterval(now, last, idleInterval, fastInterval)
		if interval > fastInterval {
			idleInterval = interval
		}
		elapsed := time.Since(cycleStart).Seconds()
		wait := time.Duration(math.Max(0, interval-elapsed) * float64(time.Second))
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// outboxCycle is one poll. returns the idle interval to carry
// forward (reset on activity, ceiling on error, as python).
func (d *Daemon) outboxCycle(ctx context.Context, fastInterval, idleInterval float64) float64 {
	if !d.connectedFn() {
		// skip polling if the irc socket is not ready to send
		timer := time.NewTimer(time.Duration(fastInterval * float64(time.Second)))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		return idleInterval
	}

	items := d.outbox.GetOutbox()
	if len(items) == 0 {
		return idleInterval
	}
	// something was queued: oz is at the keyboard
	d.touchActivity()
	idleInterval = fastInterval

	var newMsgs []sendqueue.Message
	for _, item := range items {
		mid := item.ID
		d.inFlightMu.Lock()
		if mid == "" || d.inFlight[mid] {
			d.inFlightMu.Unlock()
			continue
		}
		d.inFlightMu.Unlock()

		kind := item.Kind
		// slash commands are consumed here, never sent as chat.
		// the ui sends kind "message" for normal chat lines;
		// anything else (action/join/part/raw) is never a command.
		if kind == "privmsg" || kind == "message" {
			if _, isNP := parseNPCommand(item.Text); isNP {
				d.markInFlight(mid)
				go d.handleNPCommand(mid, item.Channel, item.Text)
				continue
			}
			// extra hook (tests/future commands): consumes,
			// owns ack
			if d.opts.Intercept != nil {
				ack := func() { d.handleAck([]string{mid}) }
				if d.opts.Intercept(mid, item.Channel, item.Text, ack) {
					d.markInFlight(mid)
					continue
				}
			}
			// /ai is consumed too: relayed to a tacitus worker
			// via bidipoqo, never sent to irc as chat (the
			// worker only answers; the daemon polls the job
			// and posts "ai task: ..." + the answer itself)
			if _, isAI := aicommand.Parse(item.Text); isAI {
				d.markInFlight(mid)
				mid, channel, text := mid, item.Channel, item.Text
				if !d.spawnAI(func(ctx context.Context) {
					d.handleAICommand(mid, channel, text)
				}) {
					// shutting down: leave unacked so the
					// item redelivers next start
					d.inFlightMu.Lock()
					delete(d.inFlight, mid)
					d.inFlightMu.Unlock()
				}
				continue
			}
		}

		d.markInFlight(mid)
		newMsgs = append(newMsgs, sendqueue.Message{
			ID:      mid,
			Channel: item.Channel,
			Text:    item.Text,
			Kind:    kind,
			TS:      item.TS,
			Extra:   item.Raw,
		})
	}
	if len(newMsgs) > 0 {
		d.logf("Enqueued %d messages from outbox", len(newMsgs))
		d.sendQueue.EnqueueMany(newMsgs)
	}
	return idleInterval
}

func (d *Daemon) markInFlight(mid string) {
	d.inFlightMu.Lock()
	d.inFlight[mid] = true
	d.inFlightMu.Unlock()
}
