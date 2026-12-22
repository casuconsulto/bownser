package daemon

import (
	"context"

	"github.com/casuconsulto/bownser/go/internal/irc"
)

// Start launches every enabled session's supervisor plus
// coordinator loops: ingest flush, kv outbox poll (kv_bridge
// sessions), heartbeat, journal retry, api listener.
func (d *Daemon) Start() {
	d.runningMu.Lock()
	if d.running {
		d.runningMu.Unlock()
		return
	}
	d.running = true
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	d.runCtx = ctx
	d.runningMu.Unlock()

	d.logf("Starting IRC Bouncer Daemon...")
	if d.drive != nil {
		d.drive.Start()
	}
	d.startAPI(ctx)
	// replay journaled outbound items; wire failures stay
	// pending and retryLoop redispatches once irc is connected
	d.replayPending()
	for _, sess := range d.sessions() {
		if !sess.enabled() {
			d.logf("account %s@%s disabled by config; supervisor not started",
				sess.userName(), sess.serverLabel())
			continue
		}
		sess.startSessionLocked(ctx)
	}
	loops := 4 // flush, heartbeat, retry, complete refresh
	if d.cfg.HolderSocket != "" {
		d.wg.Add(1) // holder link, counted here not in loops
		go func() { defer d.wg.Done(); d.holderLoop(ctx) }()
		d.logf("split mode: brain attached to holder socket %s (no irc sockets here)", d.cfg.HolderSocket)
	}
	kvOutbox := !d.cfg.KVOutboxDisabled && d.anyKVBridge()
	if kvOutbox {
		loops++
	}
	d.wg.Add(loops)
	go func() { defer d.wg.Done(); d.flushLoop(ctx) }()
	if d.cfg.KVOutboxDisabled {
		d.logf("kv outbox polling disabled (BOWNSER_KV_OUTBOX=off); " +
			"kv-transport sends queue in kv until re-enabled")
	} else if kvOutbox {
		go func() { defer d.wg.Done(); d.kvOutboxLoop(ctx) }()
	}
	if d.cfg.KVIngestDisabled {
		d.logf("kv ingest disabled (BOWNSER_KV_INGEST=off); " +
			"no ingest/heartbeat posts, push fan-out off with it")
	}
	go func() { defer d.wg.Done(); d.heartbeatLoop(ctx) }()
	go func() { defer d.wg.Done(); d.retryLoop(ctx) }()
	go func() { defer d.wg.Done(); d.completeLoop(ctx) }()
	d.logf("All daemon tasks started. Running.")
}

func (d *Daemon) anyKVBridge() bool {
	for _, sess := range d.sessions() {
		if sess.kvBridge() {
			return true
		}
	}
	return false
}

// kvOutboxLoop polls the kv outbox on each kv_bridge session
// (normally exactly one).
func (d *Daemon) kvOutboxLoop(ctx context.Context) {
	for _, sess := range d.sessions() {
		if sess.kvBridge() {
			sess.outboxLoop(ctx)
			return
		}
	}
}

func (d *Daemon) Running() bool {
	d.runningMu.Lock()
	defer d.runningMu.Unlock()
	return d.running
}

// Stop: cancel loops, stop every session (polite QUIT, send
// queue stopped without drain — unsent stays journaled and
// redelivers next start), flush burst buffers, final ingest
// flush, stop drive archiver, close journal.
func (d *Daemon) Stop() {
	d.runningMu.Lock()
	if !d.running {
		d.runningMu.Unlock()
		return
	}
	d.running = false
	cancel := d.cancel
	d.runningMu.Unlock()

	d.logf("Graceful shutdown initiated...")
	d.brainStopping.Store(true)
	if cancel != nil {
		cancel()
	}
	d.wg.Wait()
	for _, sess := range d.sessions() {
		sess.stopSessionLocked()
		sess.burst.FlushAll()
	}
	d.logf("Performing final flush of inbound events...")
	d.FlushIngest()
	if d.drive != nil {
		d.drive.Stop()
	}
	if d.outboxStore != nil {
		d.outboxStore.Close()
	}
	d.logf("IRC Bouncer Daemon stopped cleanly.")
}

// onAttemptStart clears membership before every connection attempt
// (including the first): NAMES on rejoin rebuilds it, and the
// dirty empty snapshot overwrites the stale stored list.
func (d *Daemon) onAttemptStart() {
	d.stateMu.Lock()
	if d.state.ClearAll() {
		d.usersDirty = true
		d.usersGen++
	}
	d.stateMu.Unlock()
}

// supervisorLoop is _irc_supervisor_loop via irc.Supervisor
// (backoff arithmetic lives there, f2).
func (d *Daemon) supervisorLoop(ctx context.Context) {
	supervisor := &irc.Supervisor{
		OnAttemptStart: d.onAttemptStart,
		Logf:           d.logf,
		// strict-identity fatal (433/sasl) stops retrying
		// until the account is re-enabled; strict_nick=false
		// accounts never set it.
		Fatal: d.client.Fatal,
	}
	supervisor.Run(ctx, func(ctx context.Context) error {
		d.logf("Connecting to IRC %s:%d...", d.cfg.IRCServer, d.cfg.IRCPort)
		if err := d.client.Connect(ctx); err != nil {
			return err
		}
		d.client.ReadLoop(ctx)
		return nil
	})
}
