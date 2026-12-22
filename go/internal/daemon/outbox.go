package daemon

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/casuconsulto/bownser/go/internal/irc"
	"github.com/casuconsulto/bownser/go/internal/outboxstore"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

// outbox delivery (dec 18 2026, sweep item 8): long-poll push.
// the loop holds GET /outbox?wait=25 against the relay, whose
// sqlite store wakes it the moment a send lands — one held
// request per idle window instead of the dec 11 poll ramp
// (300ms fast inside the activity window, +0.4s/poll to a 2.5s
// idle ceiling; the metered loop that burned the vercel quota
// dec 16). the ramp survives only as the fallback cadence for a
// relay that answers empty without holding (pre-long-poll
// relay, kv-rest fallback host): detected from the short hold,
// so deploy order between relay and daemon does not matter and
// a short-answering server is never hammered.
const (
	outboxLongPollSec       = 25
	outboxActivityWindowSec = 180.0
	outboxIdleMaxSec        = 2.5
	outboxIdleRampSec       = 0.4
)

// an empty answer that held at least this long was a real
// long-poll expiry: re-issue at once. shorter = fallback host.
// var, not const, so tests can shrink it.
var outboxHeldThresholdSec = 1.0

type outboxOutcome int

const (
	outboxItems        outboxOutcome = iota // items seen: drain, re-poll now
	outboxHeldEmpty                         // long-poll expired empty: re-poll now
	outboxShortEmpty                        // answered empty without holding: cadence sleep
	outboxError                             // failure; backoff already slept in cycle
	outboxDisconnected                      // irc not ready; fast-interval sleep already done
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
	delay := time.Duration(d.cfg.IRCSendDelayMS) * time.Millisecond
	if d.cfg.HolderSocket != "" {
		delay = 0 // pacing is holder-side in split mode
	}
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send:   d.client.SendRaw,
		Delay:  delay,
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
	if len(kvIDs) > 0 && d.kvBridge() {
		// kv ack is the kv_bridge account's transport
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
	if !d.kvBridge() {
		return // echo never enters kv ingest for other accounts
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

// outboxLoop holds the long-poll; see the constants above for
// the fallback-cadence contract.
func (d *Daemon) outboxLoop(ctx context.Context) {
	fastInterval := math.Max(0.1, float64(d.cfg.OutboxPollMS)/1000.0)
	idleInterval := fastInterval
	d.logf("outbox long-poll wait=%ds (fallback cadence fast=%.3fs idle-max=%.1fs)",
		outboxLongPollSec, fastInterval, outboxIdleMaxSec)

	for ctx.Err() == nil {
		cycleStart := time.Now()
		var outcome outboxOutcome
		idleInterval, outcome = d.outboxCycleWait(ctx, fastInterval, idleInterval, outboxLongPollSec)
		if outcome != outboxShortEmpty {
			continue
		}
		// fallback host answered empty without holding: the
		// dec 11 activity-aware cadence, period-based.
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

// outboxCycle is one immediate peek (wait=0), kept for tests and
// the fallback path. returns the idle interval to carry forward.
func (d *Daemon) outboxCycle(ctx context.Context, fastInterval, idleInterval float64) float64 {
	idle, _ := d.outboxCycleWait(ctx, fastInterval, idleInterval, 0)
	return idle
}

// outboxCycleWait is one long-poll (waitSec>0) or peek. returns
// the idle interval to carry forward (reset on activity, ceiling
// on error, as python) and how the cycle ended, which is what
// the loop's re-issue-vs-cadence decision keys off.
func (d *Daemon) outboxCycleWait(ctx context.Context, fastInterval, idleInterval float64, waitSec int) (float64, outboxOutcome) {
	if !d.connectedFn() {
		// skip polling if the irc socket is not ready to send;
		// queued items wait in the store, nothing is lost, and
		// the first cycle after reconnect drains them at once.
		timer := time.NewTimer(time.Duration(fastInterval * float64(time.Second)))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		return idleInterval, outboxDisconnected
	}

	started := time.Now()
	items, ok := d.outbox.GetOutboxWait(waitSec)
	if !ok {
		// api refusing (rate limit / outage): back off hard
		// instead of re-issuing into the limit. ws is the main
		// transport; kv sends (rollback/mcp) tolerate the delay.
		waitBackoff := math.Min(30, math.Max(2.5, idleInterval*2))
		timer := time.NewTimer(time.Duration(waitBackoff * float64(time.Second)))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		return waitBackoff, outboxError
	}
	if len(items) == 0 {
		if waitSec > 0 && time.Since(started).Seconds() >= outboxHeldThresholdSec {
			return idleInterval, outboxHeldEmpty
		}
		return idleInterval, outboxShortEmpty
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
		// error) leaves the item in the store for the next
		// cycle. already-dispatched dedupes inside dispatch.
		err := d.submitPersisted(outboxstore.Item{
			ID: item.ID, Source: "kv", Channel: item.Channel,
			Text: item.Text, Kind: item.Kind, TS: item.TS, Raw: item.Raw,
			User: d.userName(), Server: d.serverLabel(),
		})
		if err != nil {
			d.logf("outbox: item %s not accepted (%v); left in store", item.ID, err)
			continue
		}
		enqueued++
	}
	if enqueued > 0 {
		d.logf("Enqueued %d messages from outbox", enqueued)
	}
	return idleInterval, outboxItems
}

func (d *Daemon) markInFlight(mid string) {
	d.inFlightMu.Lock()
	d.inFlight[mid] = true
	d.inFlightMu.Unlock()
}

// submitOutbound is the shared outbound path for kv outbox items
// and f21 pubsub publishes: slash commands (/np, hook, /ai shim) are
// consumed here, never sent as chat; anything else returns the
// send-queue message. caller marks in-flight first.
func (d *Daemon) submitOutbound(mid, channel, text, kind string, ts *float64, raw map[string]any) *sendqueue.Message {
	// the ui sends kind "message" for normal chat lines;
	// anything else (action/join/part/raw) is never a command.
	if kind == "privmsg" || kind == "message" {
		// /np + /ai shim are kv_bridge features; on other
		// sessions the same text is ordinary chat.
		if _, isNP := parseNPCommand(text); isNP && d.kvBridge() {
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
		// f30 /ai deprecated shim: notice + tacitus mention as
		// ordinary irc (shim.go). no bidipoqo path in bownser.
		if prompt, isAI := parseAIShim(text); isAI && d.aiShimApplies(channel) {
			return d.handleAIShim(mid, channel, prompt)
		}
	}
	return &sendqueue.Message{
		ID: mid, Channel: channel, Text: text, Kind: kind, TS: ts, Extra: raw,
	}
}
