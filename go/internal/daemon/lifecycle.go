package daemon

// f28/f29 child lifecycle + kill switch. a child session's
// supervisor + send queue start/stop independently of the root:
// disable (oz's kill switch) cancels the child context and drops
// the irc connection, config retained in the users file; enable
// starts a fresh supervisor that rejoins the persisted channel
// set. oz's session is never touched by a child flip.

import (
	"context"
	"fmt"

	"github.com/ozmos343/bownser/go/internal/apiserver"
	"github.com/ozmos343/bownser/go/internal/config"
)

func (d *Daemon) enabled() bool { return d.enabledFlag.Load() }

// startChildLocked starts this child's send queue + supervisor
// under a context derived from the root's. idempotent.
func (d *Daemon) startChildLocked(parent context.Context) {
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()
	if d.childCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	d.childCancel = cancel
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

// stopChildLocked cancels the supervisor and drops the
// connection. idempotent; unsent queue items stay journaled and
// redeliver on re-enable (f22 semantics).
func (d *Daemon) stopChildLocked() {
	d.lifeMu.Lock()
	cancel := d.childCancel
	d.childCancel = nil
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

// SetUserEnabled is the f29 kill switch. actor must be the
// primary user (oz) or machine — a user never flips themselves
// or anyone else. the primary user cannot be disabled (legacy
// env config; oz killing his own session is a service stop, not
// a user flip). persistence first: the users file flip must land
// before runtime state changes, so a restart never resurrects a
// user oz killed.
func (d *Daemon) SetUserEnabled(actor, user string, enabled bool) error {
	root := d.rootDaemon()
	if actor != "machine" && actor != root.primaryUser() {
		return fmt.Errorf("forbidden: only %s or machine holds the kill switch",
			root.primaryUser())
	}
	if user == root.primaryUser() {
		return fmt.Errorf("primary user %s cannot be disabled via user-state", user)
	}
	var sessions []*Daemon
	for _, sess := range root.sessions() {
		if sess.isChild && sess.userName() == user {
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
			return err
		}
	} else {
		root.logf("user-state: no users file configured; %s flip is runtime-only", user)
	}
	// keep the in-memory config copy honest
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
		if enabled && running && parent != nil {
			sess.startChildLocked(parent)
		}
		if !enabled {
			sess.stopChildLocked()
		}
	}
	root.logf("user-state: %s set %s enabled=%v", actor, user, enabled)
	return nil
}

// persistChannels records a child session's channel set in the
// users file (f29 join/part durability): reconnects and
// kill-switch re-enables rejoin exactly this set. failure logs
// loudly and the wire line still goes — drift is named, never
// silent, and never wedges the join itself.
func (d *Daemon) persistChannels() {
	if !d.isChild {
		return
	}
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
// join/part control and persists it for child sessions. the
// primary session's set stays env-configured (legacy shape).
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
