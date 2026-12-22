package daemon

// session lifecycle + kill switch. every session's supervisor
// + send queue start/stop independently: disable cancels the
// session context and drops the irc connection, config
// retained in the users file; enable starts a fresh supervisor
// that rejoins the persisted channel set.

import (
	"context"
	"fmt"

	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/config"
)

func (d *Daemon) enabled() bool { return d.enabledFlag.Load() }

// startSessionLocked starts this session's send queue +
// supervisor under a context derived from the coordinator's.
// idempotent.
func (d *Daemon) startSessionLocked(parent context.Context) {
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()
	if d.sessCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	d.sessCancel = cancel
	d.client.ClearFatal()
	d.client.SetChannels(d.cfg.IRCChannels)
	d.sendQueue.Start()
	root := d.rootDaemon()
	root.wg.Add(1)
	go func() {
		defer root.wg.Done()
		d.supervisorLoop(ctx)
	}()
	d.logf("user %s@%s enabled: supervisor started (nick %s, channels %v)",
		d.userName(), d.serverLabel(), d.cfg.IRCNick, d.cfg.IRCChannels)
}

// stopSessionLocked cancels the supervisor and drops the
// connection. idempotent; unsent queue items stay journaled and
// redeliver on re-enable (f22 semantics).
func (d *Daemon) stopSessionLocked() {
	d.lifeMu.Lock()
	cancel := d.sessCancel
	d.sessCancel = nil
	d.lifeMu.Unlock()
	if cancel == nil {
		return // never started (disabled at boot / already stopped)
	}
	cancel()
	d.client.Disconnect()
	d.sendQueue.Stop()
	d.logf("user %s@%s disabled: connection dropped, config retained",
		d.userName(), d.serverLabel())
}

// SetUserEnabled is the kill switch. actor must hold the
// admin role or be machine; an actor cannot flip itself
// (admin self-disable would strand the switch). persistence
// first: the users file flip lands before runtime state
// changes, so a restart never resurrects a killed account.
// an account absent from the users file (legacy-synthesized)
// flips runtime-only, logged.
func (d *Daemon) SetUserEnabled(actor, user string, enabled bool) error {
	root := d.rootDaemon()
	if actor != "machine" && !root.isAdminUser(actor) {
		return fmt.Errorf("forbidden: only an admin account or machine holds the kill switch")
	}
	if actor == user {
		return fmt.Errorf("forbidden: %s cannot flip itself via user-state", user)
	}
	var sessions []*Daemon
	for _, sess := range root.sessions() {
		if sess.userName() == user {
			sessions = append(sessions, sess)
		}
	}
	if len(sessions) == 0 {
		return fmt.Errorf("%w: %s", apiserver.ErrUnknownUser, user)
	}
	if root.cfg.UsersFile != "" {
		found := false
		err := config.UpdateUsersFile(root.cfg.UsersFile,
			func(users []config.UserConfig) error {
				for i := range users {
					if users[i].Name == user {
						flag := enabled
						users[i].EnabledFlag = &flag
						found = true
					}
				}
				if !found {
					return fmt.Errorf("%w: %s not in users file",
						apiserver.ErrUnknownUser, user)
				}
				return nil
			})
		if err != nil {
			// synthesized legacy account: runtime-only flip
			root.logf("user-state: %v; %s flip is runtime-only", err, user)
		}
	} else {
		root.logf("user-state: no users file configured; %s flip is runtime-only", user)
	}
	for i := range root.cfg.Users {
		if root.cfg.Users[i].Name == user {
			flag := enabled
			root.cfg.Users[i].EnabledFlag = &flag
		}
	}
	root.runningMu.Lock()
	running, parent := root.running, root.runCtx
	root.runningMu.Unlock()
	for _, sess := range sessions {
		sess.enabledFlag.Store(enabled)
		flag := enabled
		sess.account.EnabledFlag = &flag
		if enabled && running && parent != nil {
			sess.startSessionLocked(parent)
		}
		if !enabled {
			sess.stopSessionLocked()
		}
	}
	root.logf("user-state: %s set %s enabled=%v", actor, user, enabled)
	return nil
}

// persistChannels records this session's channel set in the
// users file (join/part durability, every account):
// reconnects, daemon restarts, and kill-switch re-enables
// rejoin exactly this set. failure logs loudly and the wire
// line still goes — drift is named, never silent, and never
// wedges the join itself. a synthesized legacy account has
// no file entry yet: runtime set applies, file write logs.
func (d *Daemon) persistChannels() {
	root := d.rootDaemon()
	d.client.SetChannels(d.cfg.IRCChannels)
	if root.cfg.UsersFile == "" {
		d.logf("join/part: no users file; channel set %v is runtime-only",
			d.cfg.IRCChannels)
		return
	}
	channels := append([]string(nil), d.cfg.IRCChannels...)
	err := config.UpdateUsersFile(root.cfg.UsersFile,
		func(users []config.UserConfig) error {
			for i := range users {
				if users[i].Name != d.userName() {
					continue
				}
				for j := range users[i].Servers {
					if users[i].Servers[j].Name == d.serverLabel() {
						users[i].Servers[j].Channels = channels
						return nil
					}
				}
			}
			return fmt.Errorf("user %s server %s not in users file",
				d.userName(), d.serverLabel())
		})
	if err != nil {
		d.logf("join/part: persisting channels %v failed: %v (runtime set still applies)",
			channels, err)
	}
}

// noteChannelJoinPart updates the runtime channel set on a
// join/part control and persists it. uniform for every
// account.
func (d *Daemon) noteChannelJoinPart(action, channel string) {
	if action != "join" && action != "part" {
		return
	}
	changed := false
	if action == "join" {
		found := false
		for _, ch := range d.cfg.IRCChannels {
			if ch == channel {
				found = true
			}
		}
		if !found {
			d.cfg.IRCChannels = append(d.cfg.IRCChannels, channel)
			changed = true
		}
	} else {
		var kept []string
		for _, ch := range d.cfg.IRCChannels {
			if ch != channel {
				kept = append(kept, ch)
			}
		}
		if len(kept) != len(d.cfg.IRCChannels) {
			d.cfg.IRCChannels = kept
			changed = true
		}
	}
	if changed {
		d.persistChannels()
	}
}
