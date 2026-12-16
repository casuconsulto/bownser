package daemon

import (
	"context"

	"github.com/ozmos343/bownser/go/internal/irc"
)

// Start is BouncerDaemon.start: send queue, drive archiver, then
// supervisor / ingest flush / outbox poll / heartbeat loops.
func (d *Daemon) Start() {
	d.runningMu.Lock()
	if d.running {
		d.runningMu.Unlock()
		return
	}
	d.running = true
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	d.runningMu.Unlock()

	d.logf("Starting IRC Bouncer Daemon...")
	d.sendQueue.Start()
	for _, child := range d.children {
		if child.enabled {
			child.sendQueue.Start()
		}
	}
	if d.drive != nil {
		d.drive.Start()
	}
	d.startAPI(ctx)
	// f22: replay journaled outbound items; wire failures stay
	// pending and retryLoop redispatches once irc is connected
	d.replayPending()
	d.wg.Add(5)
	go func() { defer d.wg.Done(); d.supervisorLoop(ctx) }()
	for _, child := range d.children {
		if !child.enabled {
			d.logf("user %s@%s disabled by config; supervisor not started",
				child.userName(), child.serverLabel())
			continue
		}
		d.wg.Add(1)
		go func(child *Daemon) {
			defer d.wg.Done()
			child.supervisorLoop(ctx)
		}(child)
	}
	go func() { defer d.wg.Done(); d.flushLoop(ctx) }()
	go func() { defer d.wg.Done(); d.outboxLoop(ctx) }()
	go func() { defer d.wg.Done(); d.heartbeatLoop(ctx) }()
	go func() { defer d.wg.Done(); d.retryLoop(ctx) }()
	d.logf("All daemon tasks started. Running.")
}

func (d *Daemon) Running() bool {
	d.runningMu.Lock()
	defer d.runningMu.Unlock()
	return d.running
}

// Stop is BouncerDaemon.stop, order included: cancel loops, stop
// send queue (no drain — unsent stays unacked in the outbox and
// redelivers next start), flush burst buffers, final ingest flush,
// stop drive archiver, polite QUIT. the ptest intake said "send
// queue drained"; python live behavior cancels it, and live wins.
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
	if cancel != nil {
		cancel()
	}
	d.wg.Wait()
	// cancel /ai polls still waiting on a worker -- shutdown
	// does not wait out the poll (python stop() same order:
	// tasks, ai tasks, then the send queue)
	d.stopAI()

	d.sendQueue.Stop()
	for _, child := range d.children {
		if child.enabled {
			child.sendQueue.Stop()
		}
		child.burst.FlushAll()
	}
	d.burst.FlushAll()

	d.logf("Performing final flush of inbound events...")
	d.FlushIngest()

	if d.drive != nil {
		d.drive.Stop()
	}
	if d.outboxStore != nil {
		// unsent items stay journaled; replay next start
		d.outboxStore.Close()
	}
	d.client.Disconnect()
	for _, child := range d.children {
		if child.enabled {
			child.client.Disconnect()
		}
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
