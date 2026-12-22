package daemon

// f30 /ai deprecated shim (oz dec 14 amendment, built dec 16):
// /ai no longer submits a bidipoqo job from inside bownser —
// that non-irc code path is deleted (aicommand package, f8).
// the shim translates /ai into ordinary irc: a short
// deprecation notice, then a mention of tacitus carrying the
// prompt. tacitus's mention watcher (vm-side, watcher/) wakes
// him; he replies as himself. rollback = re-enable f8 from git
// history (aicommand + BIDIPOQO_* env), documented in SPEC f30.

import (
	"strings"

	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

const aiShimNotice = "/ai is deprecated — mentioning tacitus instead"

// parseAIShim: (prompt, true) for "/ai [prompt]" (bare = ""),
// ("", false) otherwise. /airplane, //ai, mid-text /ai are chat.
func parseAIShim(text string) (string, bool) {
	t := strings.TrimSpace(text)
	if len(t) < 3 || !strings.EqualFold(t[:3], "/ai") {
		return "", false
	}
	rest := t[3:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

// aiShimApplies: kv_bridge account only (elsewhere /ai is
// ordinary chat), inside the staging list when one is set.
func (d *Daemon) aiShimApplies(channel string) bool {
	if !d.kvBridge() || channel == "" {
		return false
	}
	list := d.rootDaemon().cfg.AIShimChannels
	if len(list) == 0 {
		return true
	}
	for _, c := range list {
		if strings.EqualFold(c, channel) {
			return true
		}
	}
	return false
}

// tacitusNick is the mention target: the tacitus session's
// live nick when configured, else the plain name.
func (d *Daemon) tacitusNick() string {
	if sess := d.rootDaemon().sessionFor("tacitus", ""); sess != nil {
		if nick := sess.client.Nick(); nick != "" {
			return nick
		}
	}
	return "tacitus"
}

// handleAIShim enqueues the notice (derived, id "") and returns
// the mention message carrying the command id, so the item
// acks — and ledgers source=command — after the mention lands.
// in a channel both lines go to the channel; in a dm the notice
// stays in the dm and the mention privmsgs tacitus directly.
func (d *Daemon) handleAIShim(mid, channel, prompt string) *sendqueue.Message {
	if prompt == "" {
		prompt = "ping"
	}
	nick := d.tacitusNick()
	mentionTarget := channel
	if !isChannelName(channel) {
		mentionTarget = nick
	}
	d.sendQueue.Enqueue(sendqueue.Message{
		ID: "", Channel: channel, Text: aiShimNotice,
		Kind: "privmsg", Source: "command",
	})
	d.logf("ai-shim: /ai in %s -> mention %s in %s", channel, nick, mentionTarget)
	return &sendqueue.Message{
		ID: mid, Channel: mentionTarget,
		Text: nick + ": " + prompt, Kind: "privmsg", Source: "command",
	}
}
