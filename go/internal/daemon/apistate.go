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
	}
}

func (d *Daemon) Conversations() []apiserver.Conversation {
	d.stateMu.Lock()
	snap := d.state.SnapshotAll()
	d.stateMu.Unlock()
	seen := map[string]bool{}
	var out []apiserver.Conversation
	add := func(channel string, users int) {
		if seen[channel] {
			return
		}
		seen[channel] = true
		out = append(out, apiserver.Conversation{
			ID:       "irc:" + d.cfg.IRCServer + ":" + channel,
			Protocol: "irc",
			Server:   d.cfg.IRCServer,
			Channel:  channel,
			Users:    users,
			DM:       !strings.HasPrefix(channel, "#") && !strings.HasPrefix(channel, "&"),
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
	srv := apiserver.New(apiserver.Options{
		PasscodeHash: d.cfg.APIPasscodeHash,
		Secret:       d.cfg.APISessionSecret,
		MachineToken: d.cfg.APIMachineToken,
		TrustProxy:   d.cfg.APITrustProxy,
		State:        d,
		Logf:         d.logf,
	})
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
