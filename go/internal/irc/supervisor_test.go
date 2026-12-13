// f2 reconnect backoff + heartbeat, from daemon.py
// _irc_supervisor_loop / _heartbeat_loop via the ptest intake.
package irc

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// ptest: backoff 1s doubling to 60s cap with jitter; reset after
// 30s stable uptime. python: wait = min(60, backoff + uniform(0.1,1.0)),
// then backoff = min(60, backoff*2); uptime > 30 resets backoff to 1
// before the wait is computed.
func TestBackoffSequence(t *testing.T) {
	b := NewBackoff()
	b.Rand = func() float64 { return 0 } // jitter = 0.1 exactly
	want := []float64{1.1, 2.1, 4.1, 8.1, 16.1, 32.1, 60, 60}
	for i, w := range want {
		got := b.Wait(0).Seconds()
		if got != w {
			t.Errorf("wait %d = %v, want %v", i, got, w)
		}
	}
	// stable uptime > 30s resets to the 1s floor.
	if got := b.Wait(31 * time.Second).Seconds(); got != 1.1 {
		t.Errorf("after stable uptime wait = %v, want 1.1", got)
	}
	// exactly 30s is not > 30: no reset (python comparison).
	b2 := NewBackoff()
	b2.Rand = func() float64 { return 0 }
	b2.Wait(0) // backoff now 2
	if got := b2.Wait(30 * time.Second).Seconds(); got != 2.1 {
		t.Errorf("uptime=30s wait = %v, want 2.1 (no reset)", got)
	}
	// jitter bounds: uniform(0.1, 1.0).
	b3 := NewBackoff()
	b3.Rand = func() float64 { return 1 }
	if got := b3.Wait(0).Seconds(); got != 2.0 {
		t.Errorf("max jitter wait = %v, want 2.0", got)
	}
}

func TestSupervisorReconnectsAndClearsState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	attempts, clears := 0, 0
	var waits []time.Duration
	sup := &Supervisor{
		OnAttemptStart: func() { mu.Lock(); clears++; mu.Unlock() },
		Rand:           func() float64 { return 0 },
		Sleep: func(ctx context.Context, d time.Duration) bool {
			mu.Lock()
			waits = append(waits, d)
			mu.Unlock()
			return ctx.Err() == nil
		},
	}
	done := make(chan struct{})
	go func() {
		sup.Run(ctx, func(ctx context.Context) error {
			mu.Lock()
			attempts++
			n := attempts
			mu.Unlock()
			if n >= 3 {
				cancel()
			}
			return errors.New("connection dropped")
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not stop on cancel")
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 3 || clears != 3 {
		t.Errorf("attempts=%d clears=%d, want 3/3 (state cleared before every attempt)", attempts, clears)
	}
	if len(waits) != 2 || waits[0].Seconds() != 1.1 || waits[1].Seconds() != 2.1 {
		t.Errorf("waits = %v, want [1.1s 2.1s]", waits)
	}
}

// ptest: heartbeat status ingest every 30s while connected.
// python: sleep first, skip while disconnected, status {nick, server}.
func TestHeartbeatLoop(t *testing.T) {
	if HeartbeatInterval != 30*time.Second {
		t.Errorf("HeartbeatInterval = %v, want 30s", HeartbeatInterval)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var got []Status
	connected := false
	go HeartbeatLoop(ctx, 10*time.Millisecond,
		func() bool { mu.Lock(); defer mu.Unlock(); return connected },
		func() Status { return Status{Nick: "oz[bouncer]", Server: "irc.libera.chat"} },
		func(s Status) error { mu.Lock(); got = append(got, s); mu.Unlock(); return nil },
		nil,
	)
	time.Sleep(55 * time.Millisecond)
	mu.Lock()
	if len(got) != 0 {
		t.Errorf("heartbeated while disconnected: %v", got)
	}
	connected = true
	mu.Unlock()
	deadline := time.After(2 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("only %d heartbeats while connected", n)
		case <-time.After(10 * time.Millisecond):
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if got[0].Nick != "oz[bouncer]" || got[0].Server != "irc.libera.chat" {
		t.Errorf("status = %+v", got[0])
	}
}
