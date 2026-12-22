// package holder is the connection-holder half of the
// holder/brain split (go/SESSIONS.md): it owns irc sockets,
// registration, ping/pong, pacing, and inbound buffering so
// the brain (api/state/archive) can restart without dropping
// irc presence. protocol is ndjson over a unix socket.
package holder

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/irc"
)

const Proto = 1
const maxFrame = 1 << 20
const maxBufferBytes = 8 << 20

type SessionState struct {
	Account        string   `json:"account"`
	Server         string   `json:"server"`
	Nick           string   `json:"nick,omitempty"`
	Connected      bool     `json:"connected"`
	Registered     bool     `json:"registered"`
	Enabled        bool     `json:"enabled"`
	Fatal          string   `json:"fatal,omitempty"`
	JoinedChannels []string `json:"joined_channels,omitempty"`
	ConnGen        int      `json:"conn_gen,omitempty"`
	NewestSeq      uint64   `json:"newest_seq,omitempty"`
	OldestSeq      uint64   `json:"oldest_seq,omitempty"`
}

type Frame struct {
	Type            string            `json:"type"`
	Proto           int               `json:"proto,omitempty"`
	Version         string            `json:"version,omitempty"`
	HolderBootID    string            `json:"holder_boot_id,omitempty"`
	Account         string            `json:"account,omitempty"`
	Server          string            `json:"server,omitempty"`
	Seq             uint64            `json:"seq,omitempty"`
	TSRecv          float64           `json:"ts_recv,omitempty"`
	Raw             string            `json:"raw,omitempty"`
	ReqID           string            `json:"req_id,omitempty"`
	OK              *bool             `json:"ok,omitempty"`
	Error           string            `json:"error,omitempty"`
	FromSeq         uint64            `json:"from_seq,omitempty"`
	ToSeq           uint64            `json:"to_seq,omitempty"`
	Dropped         uint64            `json:"dropped,omitempty"`
	Sessions        []SessionState    `json:"sessions,omitempty"`
	SentReqIDs      []string          `json:"sent_req_ids,omitempty"`
	Acked           map[string]uint64 `json:"acked,omitempty"`
	State           *SessionState     `json:"state,omitempty"`
	Enabled         *bool             `json:"enabled,omitempty"`
	DesiredChannels []string          `json:"desired_channels,omitempty"`
}

func Key(account, server string) string { return account + "@" + server }

type ringLine struct {
	seq uint64
	ts  float64
	raw string
}

type session struct {
	account config.UserConfig
	srv     config.ServerConfig
	client  *irc.Client
	holder  *Holder

	mu         sync.Mutex
	enabled    bool
	desired    []string
	joined     map[string]bool
	seq        uint64
	ring       []ringLine
	ringBytes  int
	dropped    uint64
	connGen    int
	cancel     context.CancelFunc
	sendQ      chan sendReq
	refreshing bool
}

type sendReq struct {
	reqID string
	raw   string
}

type Holder struct {
	cfg     config.Config
	version string
	bootID  string
	logf    func(string, ...any)

	mu       sync.Mutex
	sessions map[string]*session
	order    []*session
	brain    *brainConn
	sentIDs  []string
	ln       net.Listener
	wg       sync.WaitGroup
}

type brainConn struct {
	conn net.Conn
	out  chan Frame
	done chan struct{}
	once sync.Once
}

func (b *brainConn) close() {
	b.once.Do(func() { close(b.done); b.conn.Close() })
}

func New(cfg config.Config, version string, logf func(string, ...any)) *Holder {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	h := &Holder{
		cfg: cfg, version: version, bootID: hex.EncodeToString(b[:]),
		logf: logf, sessions: map[string]*session{},
	}
	for _, account := range cfg.Accounts() {
		for _, srv := range account.Servers {
			s := &session{
				account: account, srv: srv, holder: h,
				enabled: account.Enabled(),
				desired: append([]string(nil), srv.Channels...),
				joined:  map[string]bool{},
				sendQ:   make(chan sendReq, 4096),
			}
			prefix := "[" + account.Name + "@" + srv.Name + "] "
			s.client = irc.NewClient(irc.ClientConfig{
				Server: srv.Host, Port: srv.Port, TLS: srv.TLSEnabled(),
				Nick: srv.Nick, User: srv.User, Realname: srv.Realname,
				Channels: srv.Channels, SASLUser: srv.SASLUser,
				SASLPass: srv.SASLPass, NickServPass: srv.NickServPass,
				StrictNick: srv.StrictNickEnabled(),
				OnRawLine:  s.onRawLine,
				Logf: func(format string, args ...any) {
					logf(prefix+format, args...)
				},
			})
			h.sessions[Key(account.Name, srv.Name)] = s
			h.order = append(h.order, s)
		}
	}
	return h
}

func (h *Holder) BootID() string { return h.bootID }

// Serve listens on the unix socket and runs sessions until ctx ends.
func (h *Holder) Serve(ctx context.Context, socketPath string) error {
	if socketPath == "" {
		return errors.New("holder: no socket path configured")
	}
	if dir := filepath.Dir(socketPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	_ = os.Remove(socketPath)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		ln.Close()
		return err
	}
	h.mu.Lock()
	h.ln = ln
	h.mu.Unlock()
	defer func() {
		ln.Close()
		os.Remove(socketPath)
	}()
	for _, s := range h.order {
		h.wg.Add(1)
		go func(s *session) { defer h.wg.Done(); s.paceLoop(ctx) }(s)
		if s.enabled {
			s.start(ctx)
		}
		h.logf("holder: session %s nick %s channels %v enabled=%v",
			Key(s.account.Name, s.srv.Name), s.srv.Nick, s.desired, s.enabled)
	}
	go func() {
		<-ctx.Done()
		ln.Close()
		h.mu.Lock()
		if h.brain != nil {
			h.brain.close()
		}
		h.mu.Unlock()
		for _, s := range h.order {
			s.stop()
		}
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				h.wg.Wait()
				return nil
			}
			return err
		}
		go h.serveBrain(ctx, conn)
	}
}

func (s *session) start(parent context.Context) {
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	s.connGen++
	s.client.ClearFatal()
	s.client.SetChannels(s.desired)
	s.mu.Unlock()
	s.holder.wg.Add(1)
	go func() {
		defer s.holder.wg.Done()
		sup := &irc.Supervisor{
			Logf:  s.holder.logf,
			Fatal: s.client.Fatal,
			OnAttemptStart: func() {
				s.mu.Lock()
				s.joined = map[string]bool{}
				s.mu.Unlock()
				s.holder.emitState(s, "attempt")
			},
		}
		sup.Run(ctx, func(ctx context.Context) error {
			if err := s.client.Connect(ctx); err != nil {
				return err
			}
			s.client.ReadLoop(ctx)
			s.holder.emitState(s, "disconnected")
			return nil
		})
	}()
}

func (s *session) stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.client.Disconnect()
}

func (s *session) state() SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	joined := make([]string, 0, len(s.joined))
	for ch := range s.joined {
		joined = append(joined, ch)
	}
	sort.Strings(joined)
	st := SessionState{
		Account: s.account.Name, Server: s.srv.Name,
		Nick: s.client.Nick(), Connected: s.client.IsConnected(),
		Registered: s.client.IsRegistered(), Enabled: s.enabled,
		Fatal: s.client.Fatal(), JoinedChannels: joined,
		ConnGen: s.connGen, NewestSeq: s.seq,
	}
	if len(s.ring) > 0 {
		st.OldestSeq = s.ring[0].seq
	}
	return st
}

func (h *Holder) emitState(s *session, reason string) {
	st := s.state()
	h.sendToBrain(Frame{Type: "state", Account: st.Account, Server: st.Server, State: &st, Error: reason})
}

// onRawLine runs in the irc read loop: buffer + forward, never
// block on the brain (full brain queue fences the brain; the
// ring retains lines for replay).
func (s *session) onRawLine(raw string) {
	if len(raw) > 8192 {
		raw = raw[:8192]
	}
	s.trackOwn(raw)
	now := float64(time.Now().UnixNano()) / 1e9
	capLines := s.holder.cfg.HolderBuffer
	if capLines <= 0 {
		capLines = 10000
	}
	s.mu.Lock()
	s.seq++
	line := ringLine{seq: s.seq, ts: now, raw: raw}
	s.ring = append(s.ring, line)
	s.ringBytes += len(raw)
	for len(s.ring) > capLines || s.ringBytes > maxBufferBytes {
		s.ringBytes -= len(s.ring[0].raw)
		s.ring = s.ring[1:]
		s.dropped++
	}
	s.mu.Unlock()
	s.holder.sendToBrain(Frame{
		Type: "line", Account: s.account.Name, Server: s.srv.Name,
		Seq: line.seq, TSRecv: line.ts, Raw: raw,
	})
	if strings.Contains(raw, " 001 ") {
		s.holder.emitState(s, "registered")
	}
}

// trackOwn maintains joined set + own nick from raw echoes.
func (s *session) trackOwn(raw string) {
	ev := irc.ParseLine(raw)
	if ev == nil {
		return
	}
	own := strings.EqualFold(ev.Nick, s.client.Nick())
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case ev.Type == "join" && own:
		s.joined[ev.Channel] = true
	case ev.Type == "part" && own:
		delete(s.joined, ev.Channel)
	case ev.Type == "kick" && strings.EqualFold(ev.Target, s.client.Nick()):
		delete(s.joined, ev.Channel)
	case ev.Type == "nick" && own:
		nick := ev.Target
		if nick == "" {
			nick = ev.Text
		}
		if nick != "" {
			s.client.SetNick(nick)
		}
	}
}

func (h *Holder) sendToBrain(f Frame) {
	h.mu.Lock()
	b := h.brain
	h.mu.Unlock()
	if b == nil {
		return
	}
	select {
	case b.out <- f:
	case <-b.done:
	default:
		h.logf("holder: brain queue full; fencing brain (lines retained in ring)")
		b.close()
	}
}

func (h *Holder) serveBrain(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReaderSize(conn, 64<<10)
	readFrame := func() (Frame, error) {
		line, err := readLine(r, maxFrame)
		if err != nil {
			return Frame{}, err
		}
		var f Frame
		if err := json.Unmarshal(line, &f); err != nil {
			return Frame{}, fmt.Errorf("bad frame: %w", err)
		}
		return f, nil
	}
	hello, err := readFrame()
	if err != nil || hello.Type != "hello" {
		h.logf("holder: brain attach refused (want hello): %v", err)
		return
	}
	if hello.Proto != Proto && hello.Proto != Proto-1 {
		_ = writeFrame(conn, Frame{Type: "error", Proto: Proto,
			Error: fmt.Sprintf("protocol mismatch: holder proto %d, brain proto %d", Proto, hello.Proto)})
		return
	}
	b := &brainConn{conn: conn, out: make(chan Frame, 16384), done: make(chan struct{})}
	h.mu.Lock()
	old := h.brain
	h.brain = b
	sent := append([]string(nil), h.sentIDs...)
	h.mu.Unlock()
	if old != nil {
		h.logf("holder: new brain attached; fencing previous")
		old.close()
	}
	go func() {
		enc := json.NewEncoder(conn)
		for {
			select {
			case <-b.done:
				return
			case f := <-b.out:
				if err := enc.Encode(f); err != nil {
					b.close()
					return
				}
			}
		}
	}()
	defer func() {
		h.mu.Lock()
		if h.brain == b {
			h.brain = nil
		}
		h.mu.Unlock()
		b.close()
	}()
	// hello snapshot, then replay, then live (queue order).
	var states []SessionState
	for _, s := range h.order {
		states = append(states, s.state())
	}
	b.out <- Frame{Type: "hello", Proto: Proto, Version: h.version,
		HolderBootID: h.bootID, Sessions: states, SentReqIDs: sent}
	for _, s := range h.order {
		acked := hello.Acked[Key(s.account.Name, s.srv.Name)]
		s.mu.Lock()
		if len(s.ring) > 0 && acked+1 < s.ring[0].seq {
			b.out <- Frame{Type: "gap", Account: s.account.Name, Server: s.srv.Name,
				FromSeq: acked + 1, ToSeq: s.ring[0].seq - 1,
				Dropped: s.ring[0].seq - 1 - acked}
		}
		for _, l := range s.ring {
			if l.seq > acked {
				b.out <- Frame{Type: "line", Account: s.account.Name,
					Server: s.srv.Name, Seq: l.seq, TSRecv: l.ts, Raw: l.raw}
			}
		}
		s.mu.Unlock()
	}
	h.logf("holder: brain attached (proto %d, %s)", hello.Proto, hello.Version)
	for {
		f, err := readFrame()
		if err != nil {
			if ctx.Err() == nil {
				h.logf("holder: brain detached: %v", err)
			}
			return
		}
		h.handleBrainFrame(ctx, b, f)
	}
}

func (h *Holder) handleBrainFrame(ctx context.Context, b *brainConn, f Frame) {
	switch f.Type {
	case "ping":
		select {
		case b.out <- Frame{Type: "pong"}:
		default:
		}
	case "ack":
		if s := h.sessions[Key(f.Account, f.Server)]; s != nil {
			s.mu.Lock()
			for len(s.ring) > 0 && s.ring[0].seq <= f.Seq {
				s.ringBytes -= len(s.ring[0].raw)
				s.ring = s.ring[1:]
			}
			s.mu.Unlock()
		}
	case "send":
		s := h.sessions[Key(f.Account, f.Server)]
		if s == nil {
			h.sendResult(f.ReqID, false, "unknown session")
			return
		}
		if err := refuseRaw(f.Raw); err != nil {
			h.sendResult(f.ReqID, false, err.Error())
			return
		}
		select {
		case s.sendQ <- sendReq{reqID: f.ReqID, raw: f.Raw}:
		default:
			h.sendResult(f.ReqID, false, "holder send queue full")
		}
	case "set_account":
		if s := h.sessions[Key(f.Account, f.Server)]; s != nil {
			s.setAccount(ctx, f)
		}
	case "refresh":
		if s := h.sessions[Key(f.Account, f.Server)]; s != nil {
			s.refresh()
		}
	default:
		h.logf("holder: unknown brain frame %q dropped", f.Type)
	}
}

func refuseRaw(raw string) error {
	cmd := strings.ToUpper(strings.Fields(strings.TrimSpace(raw) + " ")[0])
	switch cmd {
	case "QUIT", "SQUIT", "AUTHENTICATE":
		return fmt.Errorf("refused raw %s via holder send", cmd)
	}
	if strings.ContainsAny(raw, "\r\n\x00") {
		return errors.New("refused raw line with control characters")
	}
	return nil
}

func (h *Holder) sendResult(reqID string, ok bool, errText string) {
	if reqID == "" {
		if !ok {
			h.logf("holder: send failed: %s", errText)
		}
		return
	}
	if ok {
		h.mu.Lock()
		h.sentIDs = append(h.sentIDs, reqID)
		if len(h.sentIDs) > 1000 {
			h.sentIDs = h.sentIDs[len(h.sentIDs)-1000:]
		}
		h.mu.Unlock()
	}
	h.sendToBrain(Frame{Type: "send_result", ReqID: reqID, OK: &ok, Error: errText})
}

func (s *session) paceLoop(ctx context.Context) {
	delay := time.Duration(s.holder.cfg.IRCSendDelayMS) * time.Millisecond
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-s.sendQ:
			if delay > 0 && !last.IsZero() {
				if wait := delay - time.Since(last); wait > 0 {
					t := time.NewTimer(wait)
					select {
					case <-ctx.Done():
						t.Stop()
						return
					case <-t.C:
					}
				}
			}
			err := s.client.SendRaw(req.raw)
			last = time.Now()
			if err != nil {
				s.holder.sendResult(req.reqID, false, err.Error())
			} else {
				s.holder.sendResult(req.reqID, true, "")
			}
		}
	}
}

func (s *session) setAccount(ctx context.Context, f Frame) {
	s.mu.Lock()
	if f.DesiredChannels != nil {
		s.desired = append([]string(nil), f.DesiredChannels...)
	}
	desired := append([]string(nil), s.desired...)
	joined := map[string]bool{}
	for ch := range s.joined {
		joined[ch] = true
	}
	enabled := s.enabled
	if f.Enabled != nil {
		enabled = *f.Enabled
		s.enabled = enabled
	}
	s.mu.Unlock()
	s.client.SetChannels(desired)
	if !enabled {
		s.stop()
		s.holder.emitState(s, "disabled")
		return
	}
	s.mu.Lock()
	running := s.cancel != nil
	s.mu.Unlock()
	if !running {
		s.start(ctx)
	} else if s.client.IsRegistered() {
		want := map[string]bool{}
		for _, ch := range desired {
			want[ch] = true
			if !joined[ch] {
				s.enqueue("", "JOIN "+ch)
			}
		}
		for ch := range joined {
			if !want[ch] {
				s.enqueue("", "PART "+ch)
			}
		}
	}
	s.holder.emitState(s, "set_account")
}

func (s *session) enqueue(reqID, raw string) {
	select {
	case s.sendQ <- sendReq{reqID: reqID, raw: raw}:
	default:
		s.holder.logf("holder: send queue full for %s", Key(s.account.Name, s.srv.Name))
	}
}

func (s *session) refresh() {
	s.mu.Lock()
	if s.refreshing {
		s.mu.Unlock()
		return
	}
	s.refreshing = true
	channels := make([]string, 0, len(s.joined))
	for ch := range s.joined {
		channels = append(channels, ch)
	}
	if len(channels) == 0 {
		channels = append(channels, s.desired...)
	}
	s.mu.Unlock()
	sort.Strings(channels)
	go func() {
		defer func() {
			s.mu.Lock()
			s.refreshing = false
			s.mu.Unlock()
		}()
		for _, ch := range channels {
			s.enqueue("", "NAMES "+ch)
			s.enqueue("", "TOPIC "+ch)
		}
	}()
}

func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > max {
			return nil, errors.New("frame too large")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, err
		}
		return buf, nil
	}
}

func writeFrame(conn net.Conn, f Frame) error {
	return json.NewEncoder(conn).Encode(f)
}
