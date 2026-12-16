package daemon

import (
	"context"
	"sort"
	"strings"

	"github.com/ozmos343/bownser/go/internal/apiserver"
)

// f20: daemon as apiserver.State. f27: conversation ids final
// shape irc:<user>:<server>:<channel-or-dm-nick> (pre-f27 alias
// irc:<server>:<channel> resolves to the primary session).

func (d *Daemon) Status() apiserver.Status {
	return d.StatusFor(d.primaryUser())
}

// StatusFor is the f27 per-user status: top-level nick/server/
// connected are the acting user's first session (primary for
// oz/machine); servers[] lists every (user, server) the acting
// user may see — primary + machine see all, others only their
// own. disabled sessions report enabled=false.
func (d *Daemon) StatusFor(user string) apiserver.Status {
	root := d.rootDaemon()
	var servers []apiserver.ServerStatus
	var mine *Daemon
	for _, sess := range root.sessions() {
		if user != "machine" && user != root.primaryUser() &&
			sess.userName() != user {
			continue
		}
		servers = append(servers, apiserver.ServerStatus{
			User:      sess.userName(),
			Server:    sess.serverLabel(),
			Nick:      sess.client.Nick(),
			Connected: sess.enabled() && sess.connectedFn != nil && sess.connectedFn(),
			Enabled:   sess.enabled(),
		})
		if mine == nil && sess.userName() == user {
			mine = sess
		}
	}
	if mine == nil {
		mine = root
	}
	return apiserver.Status{
		Nick:      mine.client.Nick(),
		Server:    mine.serverLabel(),
		Connected: mine.enabled() && mine.connectedFn != nil && mine.connectedFn(),
		Version:   root.opts.Version,
		User:      user,
		Servers:   servers,
	}
}

// ConversationsFor: machine sees every session's list; a user
// sees only their own sessions' (f27 isolation; oz's read-only
// tacitus view is f31).
func (d *Daemon) ConversationsFor(user string) []apiserver.Conversation {
	root := d.rootDaemon()
	var out []apiserver.Conversation
	for _, sess := range root.sessions() {
		if user != "machine" && sess.userName() != user {
			continue
		}
		out = append(out, sess.sessionConversations()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (d *Daemon) Conversations() []apiserver.Conversation {
	return d.ConversationsFor(d.primaryUser())
}

// sessionConversations is one session's conversation list.
func (d *Daemon) sessionConversations() []apiserver.Conversation {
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
	if d.isChild {
		// f31: a child session's configured channels are its
		// presence set; oz's read-only view lists them even if
		// the child's ui-list file predates a join. (oz's own
		// daemon-only channels stay hidden, dec 7 ruling.)
		for _, ch := range d.cfg.IRCChannels {
			ui[ch] = true
		}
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
			User:     d.userName(),
			Server:   d.serverLabel(),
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
	sess, channel, err := d.rootDaemon().resolveConversation(conversation)
	if err != nil {
		return nil, false
	}
	return sess.usersForChannel(channel)
}

func (d *Daemon) usersForChannel(channel string) ([]apiserver.User, bool) {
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
