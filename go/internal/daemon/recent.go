package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"

	"github.com/ozmos343/bownser/go/internal/irc"
)

// f24: recent ring + ui conversation list.
//
// recent: in-memory tail per conversation (bounded), the source
// a client renders on open. kv's 500-message window did this
// job; archive history lags the ndjson tail-import, so the live
// tail lives here. raw event shape, same as ws publish.
//
// ui conversations: the list oz curated (explicit joins + open
// dms, dec 7 ruling — not the daemon's whole channel set),
// persisted beside the outbox journal so it survives restarts
// and is shared across clients. seeded with #tcpdirect (the kv
// default) plus configured channels on first run; the deploy
// migration seeds it from the kv list when available.

const (
	recentPerConv = 200
	recentMaxConv = 64
)

func (d *Daemon) recordRecent(channel string, ev *irc.Event) {
	if channel == "" || ev == nil {
		return
	}
	clone := *ev
	clone.ArtIDs = nil
	if clone.Channel == "" {
		clone.Channel = channel // dm: conversation is the peer
	}
	d.recentMu.Lock()
	defer d.recentMu.Unlock()
	if d.recent == nil {
		d.recent = map[string][]*irc.Event{}
	}
	if _, ok := d.recent[channel]; !ok && len(d.recent) >= recentMaxConv {
		// evict the conversation whose tail is oldest
		oldest, oldestTS := "", 0.0
		for ch, msgs := range d.recent {
			ts := 0.0
			if len(msgs) > 0 {
				ts = msgs[len(msgs)-1].TS
			}
			if oldest == "" || ts < oldestTS {
				oldest, oldestTS = ch, ts
			}
		}
		delete(d.recent, oldest)
	}
	msgs := append(d.recent[channel], &clone)
	if len(msgs) > recentPerConv {
		msgs = append([]*irc.Event(nil), msgs[len(msgs)-recentPerConv:]...)
	}
	d.recent[channel] = msgs
}

// Recent is the apiserver RecentProvider: tail for one
// conversation id. found = conversation is known (ui list,
// joined, configured, or has a tail) even when empty.
func (d *Daemon) Recent(conversation string, limit int) (any, bool) {
	sess, channel, err := d.rootDaemon().resolveConversation(conversation)
	if err != nil {
		return nil, false
	}
	return sess.recentForChannel(channel, limit)
}

func (d *Daemon) recentForChannel(channel string, limit int) (any, bool) {
	d.recentMu.Lock()
	msgs := append([]*irc.Event(nil), d.recent[channel]...)
	d.recentMu.Unlock()
	if len(msgs) == 0 && !d.knownConversation(channel) {
		return nil, false
	}
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	if msgs == nil {
		msgs = []*irc.Event{}
	}
	return msgs, true
}

func (d *Daemon) knownConversation(channel string) bool {
	if d.uiConvListed(channel) {
		return true
	}
	for _, ch := range d.cfg.IRCChannels {
		if ch == channel {
			return true
		}
	}
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	_, ok := d.state.SnapshotAll()[channel]
	return ok
}

// conversationForEvent maps an event to its conversation:
// channel events keep the channel; a dm (privmsg/action/notice
// with no channel target) belongs to the sender. kv's
// normalizeEvent did this mapping; f24 moves it daemon-side so
// ws publish stops dropping dms.
func conversationForEvent(ev *irc.Event) string {
	if ev.Channel != "" {
		return ev.Channel
	}
	// notice with no channel is a service notice (GLOBAL,
	// NICKSERV): kv dropped it, parity keeps dropping it. a
	// notice echo carries the peer as channel and maps above.
	switch ev.Type {
	case "privmsg", "action":
		if nickRe.MatchString(ev.Nick) {
			return ev.Nick
		}
	}
	return ""
}

// --- ui conversation list ----------------------------------------

func (d *Daemon) uiConvPath() string {
	dir := d.cfg.LogDir
	if dir == "" {
		dir = "logs"
	}
	return filepath.Join(dir, "ui-conversations.json")
}

func (d *Daemon) loadUIConversations() {
	d.uiMu.Lock()
	defer d.uiMu.Unlock()
	d.uiConvs = map[string]bool{}
	data, err := os.ReadFile(d.uiConvPath())
	if err == nil {
		var stored struct {
			Conversations []string `json:"conversations"`
		}
		if json.Unmarshal(data, &stored) == nil {
			for _, c := range stored.Conversations {
				if c != "" {
					d.uiConvs[c] = true
				}
			}
		}
	}
	if len(d.uiConvs) == 0 {
		// first run: kv parity seed (#tcpdirect default, primary
		// only) plus configured channels for this session.
		if !d.isChild {
			d.uiConvs["#tcpdirect"] = true
		}
		for _, ch := range d.cfg.IRCChannels {
			d.uiConvs[ch] = true
		}
		d.saveUIConversationsLocked()
	}
}

func (d *Daemon) saveUIConversationsLocked() {
	list := make([]string, 0, len(d.uiConvs))
	for c := range d.uiConvs {
		list = append(list, c)
	}
	sort.Strings(list)
	data, err := json.Marshal(map[string]any{"conversations": list})
	if err != nil {
		return
	}
	path := d.uiConvPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		d.logf("ui conversations: mkdir: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		d.logf("ui conversations: write: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		d.logf("ui conversations: rename: %v", err)
	}
}

func (d *Daemon) uiConvListed(channel string) bool {
	d.uiMu.Lock()
	defer d.uiMu.Unlock()
	return d.uiConvs[channel]
}

func (d *Daemon) uiConvAdd(channel string) {
	if channel == "" {
		return
	}
	d.uiMu.Lock()
	if d.uiConvs == nil {
		d.uiConvs = map[string]bool{}
	}
	changed := !d.uiConvs[channel]
	d.uiConvs[channel] = true
	if changed {
		d.saveUIConversationsLocked()
	}
	d.uiMu.Unlock()
	if changed && d.apiServer != nil {
		d.apiServer.PublishConversationsFor(d.userName())
	}
}

func (d *Daemon) uiConvRemove(channel string) {
	d.uiMu.Lock()
	changed := d.uiConvs[channel]
	delete(d.uiConvs, channel)
	if changed {
		d.saveUIConversationsLocked()
	}
	d.uiMu.Unlock()
	if changed && d.apiServer != nil {
		d.apiServer.PublishConversationsFor(d.userName())
	}
}

func (d *Daemon) uiConvList() []string {
	d.uiMu.Lock()
	defer d.uiMu.Unlock()
	out := make([]string, 0, len(d.uiConvs))
	for c := range d.uiConvs {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}
