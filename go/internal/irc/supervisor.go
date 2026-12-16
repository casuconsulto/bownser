package irc

import (
	"context"
	"log"
	"math/rand/v2"
	"time"
)

// Backoff mirrors the reconnect arithmetic in daemon.py
// _irc_supervisor_loop: wait = min(60, backoff + uniform(0.1, 1.0)),
// backoff then doubles capped at 60, and a connection that stayed
// up over 30s resets backoff to 1 before its wait is computed.
type Backoff struct {
	cur  float64 // seconds
	Rand func() float64
}

func NewBackoff() *Backoff {
	return &Backoff{cur: 1.0, Rand: rand.Float64}
}

// Wait returns how long to sleep before the next attempt, given
// how long the attempt that just ended stayed up.
func (b *Backoff) Wait(uptime time.Duration) time.Duration {
	if uptime > 30*time.Second {
		b.cur = 1.0
	}
	randFn := b.Rand
	if randFn == nil {
		randFn = rand.Float64
	}
	jitter := 0.1 + 0.9*randFn() // uniform(0.1, 1.0)
	wait := b.cur + jitter
	if wait > 60 {
		wait = 60
	}
	b.cur *= 2
	if b.cur > 60 {
		b.cur = 60
	}
	return time.Duration(wait*float64(time.Second) + 0.5)
}

// Supervisor mirrors _irc_supervisor_loop: attempt, on drop wait
// out the backoff, repeat until ctx is cancelled. state clearing
// (channel_state.clear_all + users-dirty in python) is the caller's
// OnAttemptStart hook, run before every attempt including the first.
type Supervisor struct {
	OnAttemptStart func()
	// Fatal (f28 strict identity): non-empty after an attempt =
	// stop retrying, log the reason. re-enabling the user
	// starts a fresh supervisor.
	Fatal func() string
	Rand           func() float64
	// Sleep waits d or until ctx ends; returns false if ctx ended.
	// nil = real timer. injectable for tests.
	Sleep func(ctx context.Context, d time.Duration) bool
	Now   func() time.Time
	Logf  func(format string, args ...any)
}

func (s *Supervisor) Run(ctx context.Context, attempt func(ctx context.Context) error) {
	logf := s.Logf
	if logf == nil {
		logf = log.Printf
	}
	now := s.Now
	if now == nil {
		now = time.Now
	}
	sleep := s.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
				return true
			}
		}
	}
	backoff := NewBackoff()
	if s.Rand != nil {
		backoff.Rand = s.Rand
	}
	for ctx.Err() == nil {
		start := now()
		if s.OnAttemptStart != nil {
			s.OnAttemptStart()
		}
		if err := attempt(ctx); err != nil && ctx.Err() == nil {
			logf("IRC connection failure: %v", err)
		}
		if ctx.Err() != nil {
			return
		}
		if s.Fatal != nil {
			if reason := s.Fatal(); reason != "" {
				logf("IRC supervisor stopping (fatal): %s", reason)
				return
			}
		}
		wait := backoff.Wait(now().Sub(start))
		logf("Reconnecting to IRC in %.2f seconds...", wait.Seconds())
		if !sleep(ctx, wait) {
			return
		}
	}
}

// HeartbeatInterval is daemon.py HEARTBEAT_INTERVAL_SEC: the api
// calls the daemon online while its status is fresh; 30s leaves
// margin on a slow post without spamming the api.
const HeartbeatInterval = 30 * time.Second

// Status is the heartbeat status payload: real nick + server, so
// the stored status never keeps a stale placeholder.
type Status struct {
	Nick   string `json:"nick"`
	Server string `json:"server"`
}

// HeartbeatLoop mirrors _heartbeat_loop: sleep first, post a
// status-only ingest every interval, but only while the irc socket
// is up — a disconnected daemon must show offline, not heartbeat a
// lie. ingest errors are logged and the loop continues. the actual
// ingest post is f6; here it is the injected func.
func HeartbeatLoop(
	ctx context.Context,
	interval time.Duration,
	connected func() bool,
	status func() Status,
	ingest func(Status) error,
	logf func(format string, args ...any),
) {
	if logf == nil {
		logf = log.Printf
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !connected() {
			continue
		}
		if err := ingest(status()); err != nil {
			logf("Error in heartbeat loop: %v", err)
		}
	}
}
