package daemon

import (
	"context"
	"path/filepath"
	"time"

	"github.com/casuconsulto/bownser/go/internal/outboxstore"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

// f22 daemon wiring: every outbound item (ws publish, kv outbox
// item) is journaled + fsynced before dispatch; ack journals
// before the transport ack (send_state sent / kv ack); pending
// items replay on boot and redispatch after wire failures.
// store nil (BOWNSER_OUTBOX_PATH=off, or journal open failed) =
// f21 in-memory behavior, logged loudly at startup: irc keeps
// working, persistence is the thing that's degraded, and the
// log says so instead of pretending.

func (d *Daemon) openOutboxStore() {
	path := d.cfg.OutboxJournalPath
	if path == "off" {
		d.logf("outbox journal disabled (BOWNSER_OUTBOX_PATH=off); " +
			"outbound persistence off, mark-read in-memory only")
		return
	}
	if path == "" {
		dir := d.daemonLogDir
		if dir == "" {
			dir = "logs"
		}
		path = filepath.Join(dir, "outbox-journal.ndjson")
	}
	store, err := outboxstore.Open(path, outboxstore.Options{
		MaxPending:    d.cfg.OutboxMaxPending,
		DefaultUser:   d.defaultUser(),
		DefaultServer: d.cfg.IRCServer,
		Logf:          d.logf,
	})
	if err != nil {
		d.logf("outbox journal: open %s failed: %v; continuing "+
			"WITHOUT outbound persistence (f21 behavior)", path, err)
		return
	}
	d.outboxStore = store
	if n := store.PendingCount(); n > 0 {
		d.logf("outbox journal: %d pending item(s) recovered from %s", n, path)
	}
}

// handleMarkRead journals a read marker before apiserver
// broadcasts it (f21 deferral, f27 per-user). returns the
// canonical final-shape conversation id. store nil = in-memory.
func (d *Daemon) handleMarkRead(user, conversation, eventID string) (string, error) {
	sess, channel, err := d.rootDaemon().resolveConversation(conversation)
	if err != nil {
		return "", err
	}
	if sess.userName() != user && user != "machine" {
		return "", errForbiddenConversation
	}
	canonical := sess.conversationID(channel)
	if d.rootDaemon().outboxStore == nil {
		return canonical, nil
	}
	return canonical, d.rootDaemon().outboxStore.MarkRead(sess.userName(), canonical, eventID)
}

func (d *Daemon) initialMarkRead() map[string]map[string]string {
	if d.outboxStore == nil {
		return nil
	}
	return d.outboxStore.AllMarkReads()
}

// claimInFlight atomically marks dispatched; false = already
// dispatched (dedupe across ws/kv/retry/replay races).
func (d *Daemon) claimInFlight(mid string) bool {
	d.inFlightMu.Lock()
	defer d.inFlightMu.Unlock()
	if d.inFlight[mid] {
		return false
	}
	d.inFlight[mid] = true
	return true
}

func (d *Daemon) clearInFlight(mid string) {
	d.inFlightMu.Lock()
	delete(d.inFlight, mid)
	d.inFlightMu.Unlock()
}

// handleSendFail: wire send failed, item stays journaled;
// clearing dispatched lets the retry loop redispatch it when
// connected. derived messages (id "") never reach here.
func (d *Daemon) handleSendFail(msg sendqueue.Message) {
	d.clearInFlight(msg.ID)
	d.logf("outbox: send failed for %s; stays queued for retry", msg.ID)
}

// submitPersisted is the one entry for outbound items: journal
// first (fsync), then dispatch. duplicates are idempotent:
// pending = already queued (republish queued), acked = already
// sent (republish sent / kv-ack without resending). error =
// refused (queue full / journal write failed), nothing sent.
func (d *Daemon) submitPersisted(item outboxstore.Item) error {
	d = d.rootDaemon() // journal lives on the root (f27)
	if item.User == "" {
		item.User = d.defaultUser()
	}
	if item.Server == "" {
		item.Server = d.cfg.IRCServer
	}
	if d.outboxStore != nil {
		res, err := d.outboxStore.Enqueue(item)
		if err != nil {
			return err
		}
		switch res {
		case outboxstore.DuplicateAcked:
			if item.Source == "ws" || item.Source == "api" {
				d.apiServer.PublishSendStateFor(item.User, item.ClientID, "sent")
			} else {
				// journal ack landed earlier, kv ack didn't:
				// ack kv now, never resend
				d.api.Ack([]string{item.ID})
			}
			return nil
		case outboxstore.DuplicatePending:
			if stored, ok := d.outboxStore.Get(item.ID); ok {
				item = stored
			}
		}
	}
	d.dispatch(item)
	return nil
}

// dispatch routes a persisted item to its (user, server)
// session (f27 outbox routing by namespace). a missing or
// disabled session leaves the item journaled — never sent on
// the wrong connection, never dropped.
func (d *Daemon) dispatch(item outboxstore.Item) {
	root := d.rootDaemon()
	user := item.User
	if user == "" {
		user = root.defaultUser()
	}
	sess := root.sessionFor(user, item.Server)
	if sess == nil {
		root.logf("outbox: no session for %s@%s; item %s stays queued",
			user, item.Server, item.ID)
		return
	}
	if !sess.enabled() {
		return // disabled user: stays journaled until f28 enables
	}
	sess.dispatchLocal(item)
}

// dispatchLocal routes a persisted item through submitOutbound
// (slash commands consumed, f7 pacing/sanitization/echo) on
// this session. already-dispatched items are skipped;
// send_state queued publishes before dispatch so lifecycle
// order is queued -> sent even when the queue drains instantly.
func (d *Daemon) dispatchLocal(item outboxstore.Item) {
	if !d.claimInFlight(item.ID) {
		if item.Source == "ws" || item.Source == "api" {
			d.apiServer.PublishSendStateFor(d.userName(), item.ClientID, "queued")
		}
		return
	}
	if item.Source == "ws" || item.Source == "api" {
		d.apiServer.PublishSendStateFor(d.userName(), item.ClientID, "queued")
	}
	if item.Kind == "control" {
		action, _ := item.Raw["action"].(string)
		user, _ := item.Raw["user"].(string)
		msg, err := d.executeControl(item.ID, item.Channel, action, item.Text, user)
		if err != nil {
			// validated before journal; a replay-time failure is
			// logged and acked so the journal cannot wedge.
			d.logf("control %s %q failed at dispatch: %v", action, item.Text, err)
			d.handleAck([]string{item.ID})
			return
		}
		if msg != nil {
			msg.Source = "command" // f33: slash/control-generated
			msg.User, msg.Server = d.userName(), d.serverLabel()
			d.sendQueue.Enqueue(*msg)
		}
		return
	}
	if msg := d.submitOutbound(item.ID, item.Channel, item.Text,
		item.Kind, item.TS, item.Raw); msg != nil {
		if msg.Source == "" {
			msg.Source = item.Source // ws|kv|api (f33)
		}
		msg.User, msg.Server = d.userName(), d.serverLabel()
		d.sendQueue.Enqueue(*msg)
	}
}

// replayPending dispatches recovered journal items in order.
// called on Start; items whose wire send fails stay pending
// and the retry loop redispatches once connected, so replay
// before irc connect is safe.
func (d *Daemon) replayPending() {
	if d.outboxStore == nil {
		return
	}
	pending := d.outboxStore.Pending()
	if len(pending) == 0 {
		return
	}
	d.logf("outbox journal: replaying %d pending item(s)", len(pending))
	for _, item := range pending {
		d.dispatch(item)
	}
}

// retryLoop redispatches pending-but-undispatched items (wire
// failures, replay-before-connect) once irc is up. 1s tick;
// dispatch dedupe makes it harmless when idle.
func (d *Daemon) retryLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if d.outboxStore == nil {
				continue
			}
			for _, item := range d.outboxStore.Pending() {
				// per-session gate: one user's down socket
				// never blocks another's redispatch (f27)
				user := item.User
				if user == "" {
					user = d.defaultUser()
				}
				sess := d.sessionFor(user, item.Server)
				if sess == nil || !sess.enabled() ||
					sess.connectedFn == nil || !sess.connectedFn() {
					continue
				}
				d.dispatch(item)
			}
		}
	}
}

// journalAck fsyncs the ack record before any transport ack.
// failure logs and continues: the item will replay after
// restart (duplicate, at-least-once) rather than wedge.
func (d *Daemon) journalAck(ids []string) {
	store := d.rootDaemon().outboxStore
	if store == nil {
		return
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := store.Ack(id); err != nil {
			d.logf("outbox journal: ack %s failed: %v "+
				"(will replay after restart)", id, err)
		}
	}
}
