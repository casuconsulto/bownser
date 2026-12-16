package daemon

import (
	"context"
	"sort"
	"strings"

	"github.com/ozmos343/bownser/go/internal/apiserver"
)

// f20: daemon as apiserver.State. conversation ids namespaced
// irc:<server>:<channel-or-dm-nick> from day one (f25 multi-
// server / f26 discord additive later).

func (d *Daemon) Status() apiserver.Status {
	return apiserver.Status{
		Nick:      d.cfg.IRCNick,
		Server:    d.cfg.IRCServer,
		Connected: d.connectedFn != nil && d.connectedFn(),
		Version:   d.opts.Version,
	}
}

func (d *Daemon) Conversations() []apiserver.Conversation {
	d.stateMu.Lock()
	snap := d.state.SnapshotAll()
	topics := map[string]string{}
	for ch := range snap {
		topics[ch] = d.state.Topic(ch)
	}
	for _, ch := range d.cfg.IRCChannels {
		topics[ch] = d.state.Topic(ch)
	}
	d.stateMu.Unlock()
	seen := map[string]bool{}
	var out []apiserver.Conversation
	ui := map[string]bool{}
	for _, ch := range d.uiConvList() {
		ui[ch] = true
	}
	add := func(channel string, users int) {
		if seen[channel] {
			return
		}
		seen[channel] = true
		dm := !strings.HasPrefix(channel, "#") && !strings.HasPrefix(channel, "&")
		if dm && users == 0 {
			users = 1
		}
		out = append(out, apiserver.Conversation{
			ID:       d.conversationID(channel),
			Protocol: "irc",
			Server:   d.cfg.IRCServer,
			Channel:  channel,
			Users:    users,
			DM:       dm,
			Topic:    topics[channel],
			UI:       ui[channel],
		})
	}
	for _, ch := range d.cfg.IRCChannels {
		add(ch, len(snap[ch]))
	}
	for ch, users := range snap {
		if len(users) == 0 {
			continue // cleared-channel tombstone, not a conversation
		}
		add(ch, len(users))
	}
	// f24: ui-list conversations always present (open dms, joined
	// channels not yet in the snapshot), flagged UI.
	for ch := range ui {
		add(ch, len(snap[ch]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// startAPI launches the f20 listener when configured. default
// off; unconfigured auth fails closed (log + no listener, daemon
// continues — irc is the job, api is additive).
func (d *Daemon) startAPI(ctx context.Context) {
	addr := d.cfg.APIListenAddr
	if addr == "" {
		return
	}
	srv := d.apiServer
	if !srv.Configured() {
		d.logf("api: BOWNSER_API_LISTEN set but no auth material " +
			"(BOUNCER_UI_PASSCODE_HASH/BOUNCER_UI_SECRET/BOWNSER_API_TOKEN); " +
			"refusing to start api listener (fail closed)")
		return
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.logf("api: listening on %s (auth required on every endpoint)", addr)
		if err := srv.ListenAndServe(ctx, addr); err != nil {
			d.logf("api: listener error: %v", err)
		}
	}()
}

// Users is f23 snapshot-on-request: current membership + modes
// for one conversation, replacing (at f24) users-dirty snapshot
// shipping through ingest. unknown channel = not found; a
// configured channel with no membership yet is found-empty; a
// dm conversation reports its single peer row.
func (d *Daemon) Users(conversation string) ([]apiserver.User, bool) {
	channel, err := d.parseConversation(conversation)
	if err != nil {
		return nil, false
	}
	if !strings.HasPrefix(channel, "#") && !strings.HasPrefix(channel, "&") {
		return []apiserver.User{{Nick: channel}}, true
	}
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	snap := d.state.SnapshotAll()
	rows, known := snap[channel]
	if !known {
		for _, ch := range d.cfg.IRCChannels {
			if ch == channel {
				known = true
				break
			}
		}
	}
	if !known {
		return nil, false
	}
	users := make([]apiserver.User, 0, len(rows))
	for _, row := range rows {
		users = append(users, apiserver.User{
			Nick: row.Nick, Modes: row.Modes, Prefix: row.Prefix,
		})
	}
	return users, true
}
