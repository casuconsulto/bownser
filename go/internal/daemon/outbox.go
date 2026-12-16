package daemon

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ozmos343/bownser/go/internal/aicommand"
	"github.com/ozmos343/bownser/go/internal/irc"
	"github.com/ozmos343/bownser/go/internal/outboxstore"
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
		OnFail: d.handleSendFail,
		OnEcho: d.handleOutboundEcho,
		OnSent: d.handleSentLedger, // f33 ack seam
		Logf:   d.logf,
	})
}

// handleAck is _handle_ack: ack to the api, clear in-flight either
// way (a failed ack must not wedge the message forever). ws ids
// (f21 pubsub publishes) ack as send_state envelopes, never kv.
// f22: journal ack fsyncs first, transport ack after — crash
// between them redelivers from kv / client resends by client_id
// and the tombstone dedupes without resending.
func (d *Daemon) handleAck(ids []string) {
	if len(ids) == 0 {
		return
	}
	d.journalAck(ids)
	var kvIDs []string
	for _, id := range ids {
		if strings.HasPrefix(id, "ws:") || strings.HasPrefix(id, "api:") {
			if d.apiServer != nil {
				clientID := strings.TrimPrefix(
					strings.TrimPrefix(id, "ws:"), "api:")
				d.apiServer.PublishSendStateFor(d.userName(), clientID, "sent")
			}
		} else {
			kvIDs = append(kvIDs, id)
		}
	}
	success := true
	if len(kvIDs) > 0 && !d.isChild {
		// kv ack is the primary user's transport (f27)
		success = d.rootDaemon().api.Ack(kvIDs)
	}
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
	// only chat kinds echo as rows; control/raw/join/part lines
	// are not messages (f32: MODE/KICK must never render as chat).
	switch msg.Kind {
	case "privmsg", "message", "action", "notice", "":
	default:
		return
	}
	d.touchActivity()
	now := float64(time.Now().UnixNano()) / 1e9
	echoType := "privmsg"
	if msg.Kind == "action" {
		echoType = "action"
	}
	if msg.Kind == "notice" {
		echoType = "notice"
	}
	d.stateMu.Lock()
	prefix := d.state.PrefixFor(msg.Channel, d.client.Nick())
	d.stateMu.Unlock()
	echo := &irc.Event{
		ID:      fmt.Sprintf("echo-%s-%d", msg.ID, int64(now*1000)),
		TS:      now,
		Type:    echoType,
		Channel: msg.Channel,
		Nick:    d.client.Nick(),
		Target:  msg.Channel,
		Text:    msg.Text,
		Echo:    true,
		Prefix:  &prefix,
	}
	d.logNDJSON(echo)
	d.recordRecent(msg.Channel, echo)
	d.publishEvent(echo)
	if d.isChild {
		return // f27: child echo never enters oz's kv ingest
	}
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
	defer d.handleAck([]string{mid})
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

	items, ok := d.outbox.GetOutbox()
	if !ok {
		// kv refusing (rate limit / outage): back off hard
		// instead of polling at fast cadence into the limit.
		// ws is the primary transport since f24; kv sends
		// (rollback/mcp) tolerate the delay, kv quota does not
		// tolerate the hammering.
		waitSec := math.Min(30, math.Max(2.5, idleInterval*2))
		timer := time.NewTimer(time.Duration(waitSec * float64(time.Second)))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		return waitSec
	}
	if len(items) == 0 {
		return idleInterval
	}
	// something was queued: oz is at the keyboard
	d.touchActivity()
	idleInterval = fastInterval

	enqueued := 0
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		// f22: journal before dispatch; refusal (full/journal
		// error) leaves the item in kv for the next poll.
		// already-dispatched dedupes inside dispatch.
		err := d.submitPersisted(outboxstore.Item{
			ID: item.ID, Source: "kv", Channel: item.Channel,
			Text: item.Text, Kind: item.Kind, TS: item.TS, Raw: item.Raw,
			User: d.primaryUser(), Server: d.cfg.IRCServer,
		})
		if err != nil {
			d.logf("outbox: item %s not accepted (%v); left in kv", item.ID, err)
			continue
		}
		enqueued++
	}
	if enqueued > 0 {
		d.logf("Enqueued %d messages from outbox", enqueued)
	}
	return idleInterval
}

func (d *Daemon) markInFlight(mid string) {
	d.inFlightMu.Lock()
	d.inFlight[mid] = true
	d.inFlightMu.Unlock()
}

// submitOutbound is the shared outbound path for kv outbox items
// and f21 pubsub publishes: slash commands (/np, hook, /ai) are
// consumed here, never sent as chat; anything else returns the
// send-queue message. caller marks in-flight first.
func (d *Daemon) submitOutbound(mid, channel, text, kind string, ts *float64, raw map[string]any) *sendqueue.Message {
	// the ui sends kind "message" for normal chat lines;
	// anything else (action/join/part/raw) is never a command.
	if kind == "privmsg" || kind == "message" {
		// /np + /ai are oz-session features; on a child session
		// the same text is ordinary chat (f27; /ai shim is f30).
		if _, isNP := parseNPCommand(text); isNP && !d.isChild {
			go d.handleNPCommand(mid, channel, text)
			return nil
		}
		// extra hook (tests/future commands): consumes, owns ack
		if d.opts.Intercept != nil {
			ack := func() { d.handleAck([]string{mid}) }
			if d.opts.Intercept(mid, channel, text, ack) {
				return nil
			}
		}
		// f32: known slash commands execute as control events;
		// unknown slash falls through as chat (parity). // is an
		// escaped literal slash.
		if strings.HasPrefix(strings.TrimSpace(text), "//") {
			return &sendqueue.Message{
				ID: mid, Channel: channel, Kind: kind, TS: ts, Extra: raw,
				Text: strings.TrimSpace(text)[1:],
			}
		}
		if action, arg, ok := parseSlashCommand(text); ok {
			msg := d.slashToMessage(mid, channel, action, arg)
			if msg != nil && msg.Source == "" {
				msg.Source = "command" // f33
			}
			return msg
		}
		// /ai is consumed too: relayed to a tacitus worker via
		// bidipoqo, never sent to irc as chat
		if _, isAI := aicommand.Parse(text); isAI && !d.isChild {
			if !d.spawnAI(func(ctx context.Context) {
				d.handleAICommand(mid, channel, text)
			}) {
				// shutting down: leave unacked; f22 journal
				// replays it next start (kv redelivery too)
				d.clearInFlight(mid)
			}
			return nil
		}
	}
	return &sendqueue.Message{
		ID: mid, Channel: channel, Text: text, Kind: kind, TS: ts, Extra: raw,
	}
}
