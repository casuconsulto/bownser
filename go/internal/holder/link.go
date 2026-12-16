package holder

// brain-side link to a holder process.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

type Link struct {
	conn net.Conn
	enc  *json.Encoder
	mu   sync.Mutex // encoder

	Hello Frame

	pendingMu sync.Mutex
	pending   map[string]chan error
	closed    chan struct{}
	closeOnce sync.Once
}

// Dial attaches to the holder: sends hello with acked
// watermarks, reads holder hello, then delivers frames to
// onFrame from a goroutine. send_result frames are routed to
// waiting Send callers and not delivered to onFrame.
func Dial(ctx context.Context, socketPath, version string,
	acked map[string]uint64, onFrame func(Frame)) (*Link, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, err
	}
	l := &Link{
		conn: conn, enc: json.NewEncoder(conn),
		pending: map[string]chan error{}, closed: make(chan struct{}),
	}
	if err := l.write(Frame{Type: "hello", Proto: Proto, Version: version, Acked: acked}); err != nil {
		conn.Close()
		return nil, err
	}
	r := bufio.NewReaderSize(conn, 64<<10)
	line, err := readLine(r, maxFrame)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if err := json.Unmarshal(line, &l.Hello); err != nil {
		conn.Close()
		return nil, err
	}
	if l.Hello.Type == "error" {
		conn.Close()
		return nil, errors.New(l.Hello.Error)
	}
	if l.Hello.Type != "hello" {
		conn.Close()
		return nil, fmt.Errorf("holder: expected hello, got %q", l.Hello.Type)
	}
	go l.readLoop(r, onFrame)
	return l, nil
}

func (l *Link) readLoop(r *bufio.Reader, onFrame func(Frame)) {
	defer l.Close()
	for {
		line, err := readLine(r, maxFrame)
		if err != nil {
			return
		}
		var f Frame
		if json.Unmarshal(line, &f) != nil {
			continue // malformed frame: drop, never crash
		}
		if f.Type == "send_result" {
			l.pendingMu.Lock()
			ch := l.pending[f.ReqID]
			delete(l.pending, f.ReqID)
			l.pendingMu.Unlock()
			if ch != nil {
				if f.OK != nil && *f.OK {
					ch <- nil
				} else {
					ch <- errors.New(f.Error)
				}
			}
			continue
		}
		if onFrame != nil {
			onFrame(f)
		}
	}
}

func (l *Link) write(f Frame) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.closed:
		return errors.New("holder link closed")
	default:
	}
	return l.enc.Encode(f)
}

func (l *Link) Close() {
	l.closeOnce.Do(func() {
		close(l.closed)
		l.conn.Close()
		l.pendingMu.Lock()
		for id, ch := range l.pending {
			ch <- errors.New("holder link closed")
			delete(l.pending, id)
		}
		l.pendingMu.Unlock()
	})
}

func (l *Link) Closed() <-chan struct{} { return l.closed }

// Send queues one raw line holder-side and waits for the wire
// result. no timeout: pacing backlog can take minutes; link
// death unblocks with an error.
func (l *Link) Send(account, server, reqID, raw string) error {
	ch := make(chan error, 1)
	l.pendingMu.Lock()
	l.pending[reqID] = ch
	l.pendingMu.Unlock()
	if err := l.write(Frame{Type: "send", Account: account, Server: server, ReqID: reqID, Raw: raw}); err != nil {
		l.pendingMu.Lock()
		delete(l.pending, reqID)
		l.pendingMu.Unlock()
		return err
	}
	select {
	case err := <-ch:
		return err
	case <-l.closed:
		return errors.New("holder link closed")
	}
}

func (l *Link) Ack(account, server string, seq uint64) {
	_ = l.write(Frame{Type: "ack", Account: account, Server: server, Seq: seq})
}

func (l *Link) SetAccount(account, server string, enabled *bool, desired []string) {
	_ = l.write(Frame{Type: "set_account", Account: account, Server: server,
		Enabled: enabled, DesiredChannels: desired})
}

func (l *Link) Refresh(account, server string) {
	_ = l.write(Frame{Type: "refresh", Account: account, Server: server})
}

func (l *Link) Ping() { _ = l.write(Frame{Type: "ping"}) }

// WaitClosed blocks until the link drops or ctx ends.
func (l *Link) WaitClosed(ctx context.Context) {
	select {
	case <-l.closed:
	case <-ctx.Done():
	}
}

var _ = time.Now
