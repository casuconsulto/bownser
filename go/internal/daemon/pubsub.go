package daemon

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/ozmos343/bownser/go/internal/apiserver"
	"github.com/ozmos343/bownser/go/internal/irc"
	"github.com/ozmos343/bownser/go/internal/outboxstore"
)

// f21 daemon wiring: pubsub publish points + client command
// routing. client messages go through submitOutbound, the exact
// path outbox items take (slash commands consumed, pacing,
// sanitization, echo) — one outbound semantics, two transports.
// f22 journals them first (persist.go); ws ids ("ws:<client_id>")
// ack as send_state envelopes instead of kv acks.

var wsSeq atomic.Uint64

func (d *Daemon) conversationID(channel string) string {
	return "irc:" + d.cfg.IRCServer + ":" + channel
}

// publishEvent mirrors an ingest-bound event to ws subscribers.
func (d *Daemon) publishEvent(ev *irc.Event) {
	if d.apiServer == nil || ev.Channel == "" {
		return
	}
	clone := *ev
	clone.ArtIDs = nil // daemon-internal, as ingest strips it
	d.apiServer.PublishEvent(d.conversationID(ev.Channel), &clone)
}

func (d *Daemon) publishUsers(channel string) {
	if d.apiServer == nil {
		return
	}
	d.stateMu.Lock()
	snap := d.state.SnapshotAll()
	d.stateMu.Unlock()
	if channel != "" {
		users := snap[channel]
		if users == nil {
			users = nil
		}
		d.apiServer.PublishUsers(d.conversationID(channel), users)
		return
	}
	// quit/nick touch every channel: publish each snapshot
	for ch, users := range snap {
		d.apiServer.PublishUsers(d.conversationID(ch), users)
	}
}

// parseConversation validates irc:<server>:<channel> against
// this daemon's server (f25 multi-server routes by server then).
func (d *Daemon) parseConversation(id string) (string, error) {
	prefix := "irc:" + d.cfg.IRCServer + ":"
	if !strings.HasPrefix(id, prefix) {
		return "", fmt.Errorf("unknown conversation %q", id)
	}
	channel := strings.TrimPrefix(id, prefix)
	if channel == "" || strings.ContainsAny(channel, " \r\n\x00") {
		return "", errors.New("bad channel in conversation id")
	}
	return channel, nil
}

func (d *Daemon) handlePubsubCommand(cmd apiserver.Command) error {
	channel, err := d.parseConversation(cmd.Conversation)
	if err != nil {
		return err
	}
	clientID := cmd.ClientID
	if clientID == "" {
		clientID = fmt.Sprintf("srv-%d", wsSeq.Add(1))
	}
	mid := "ws:" + clientID
	d.touchActivity()

	// f22: journal (fsync) before dispatch; submitPersisted
	// publishes send_state queued, dedupes by client_id, and
	// refuses honestly when the queue is full — the ack
	// envelope apiserver sends after this returns now means
	// persisted, not just accepted.
	item := outboxstore.Item{
		ID: mid, Source: "ws", ClientID: clientID, Channel: channel,
	}
	switch cmd.Type {
	case "message":
		kind := cmd.Kind
		if kind == "" {
			kind = "privmsg"
		}
		if kind != "privmsg" && kind != "action" && kind != "message" {
			return fmt.Errorf("bad message kind %q", kind)
		}
		item.Text, item.Kind = cmd.Text, kind
	case "control":
		switch cmd.Action {
		case "join":
			item.Kind = "join"
		case "part":
			item.Kind, item.Text = "part", cmd.Text
		case "topic":
			item.Kind, item.Text = "raw", "TOPIC "+channel+" :"+cmd.Text
		case "mode":
			item.Kind, item.Text = "raw", "MODE "+channel+" "+cmd.Text
		case "raw":
			item.Kind, item.Text = "raw", cmd.Text
		default:
			return fmt.Errorf("unknown control action %q", cmd.Action)
		}
	default:
		return fmt.Errorf("unknown command type %q", cmd.Type)
	}
	return d.submitPersisted(item)
}
