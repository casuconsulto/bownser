package daemon

// session transport seam: local irc client (single-process)
// or remote holder link (split mode). same session code above
// the seam; only process topology differs.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/casuconsulto/bownser/go/internal/holder"
	"github.com/casuconsulto/bownser/go/internal/irc"
)

type transport interface {
	Nick() string
	SetNick(string)
	IsConnected() bool
	IsRegistered() bool
	Fatal() string
	ClearFatal()
	SetChannels([]string)
	SendRaw(string) error
	Disconnect()
	Connect(context.Context) error
	ReadLoop(context.Context)
}

// remoteTransport is one session's view of the holder.
type remoteTransport struct {
	sess *Daemon

	mu         sync.Mutex
	nick       string
	connected  bool
	registered bool
	fatal      string
	joined     []string
}

func (t *remoteTransport) Nick() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.nick != "" {
		return t.nick
	}
	return t.sess.cfg.IRCNick
}
func (t *remoteTransport) SetNick(n string) {
	t.mu.Lock()
	t.nick = n
	t.mu.Unlock()
}
func (t *remoteTransport) IsConnected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connected
}
func (t *remoteTransport) IsRegistered() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.registered
}
func (t *remoteTransport) Fatal() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fatal
}
func (t *remoteTransport) ClearFatal() {
	t.mu.Lock()
	t.fatal = ""
	t.mu.Unlock()
}
func (t *remoteTransport) SetChannels(channels []string) {
	root := t.sess.rootDaemon()
	if link := root.holderLink(); link != nil {
		link.SetAccount(t.sess.userName(), t.sess.serverLabel(), nil, channels)
	}
}
func (t *remoteTransport) SendRaw(line string) error {
	root := t.sess.rootDaemon()
	link := root.holderLink()
	if link == nil {
		return errors.New("holder not attached")
	}
	reqID := fmt.Sprintf("brain-%d", atomic.AddUint64(&root.sendSeq, 1))
	return link.Send(t.sess.userName(), t.sess.serverLabel(), reqID, line)
}
func (t *remoteTransport) Disconnect() {
	// brain-side disconnect of one session = holder set_account
	// disabled; brain shutdown never sends this (holder keeps
	// irc up across brain restarts by design).
	root := t.sess.rootDaemon()
	if root.brainStopping.Load() {
		return
	}
	if link := root.holderLink(); link != nil {
		off := false
		link.SetAccount(t.sess.userName(), t.sess.serverLabel(), &off, nil)
	}
	t.mu.Lock()
	t.connected, t.registered = false, false
	t.mu.Unlock()
}
func (t *remoteTransport) Connect(context.Context) error {
	// holder owns connection; brain supervisor loop just waits
	// for link state. enable push happens in startSession.
	return nil
}
func (t *remoteTransport) ReadLoop(ctx context.Context) {
	<-ctx.Done()
}

func (t *remoteTransport) applyState(st holder.SessionState) {
	t.mu.Lock()
	if st.Nick != "" {
		t.nick = st.Nick
	}
	t.connected = st.Connected
	t.registered = st.Registered
	t.fatal = st.Fatal
	t.joined = st.JoinedChannels
	t.mu.Unlock()
}

// --- brain link management (coordinator) ---

func (d *Daemon) holderLink() *holder.Link {
	d.holderMu.Lock()
	defer d.holderMu.Unlock()
	return d.link
}

func (d *Daemon) holderMode() bool {
	return d.rootDaemon().cfg.HolderSocket != ""
}

// ack watermark persisted across brain restarts, keyed by
// holder boot id.
type ackFile struct {
	BootID string            `json:"boot_id"`
	Acked  map[string]uint64 `json:"acked"`
}

func (d *Daemon) ackPath() string {
	dir := d.daemonLogDir
	if dir == "" {
		dir = "logs"
	}
	return filepath.Join(dir, "holder-acked.json")
}

func (d *Daemon) loadAcked() ackFile {
	var af ackFile
	if data, err := os.ReadFile(d.ackPath()); err == nil {
		_ = json.Unmarshal(data, &af)
	}
	if af.Acked == nil {
		af.Acked = map[string]uint64{}
	}
	return af
}

func (d *Daemon) saveAckedLocked() {
	data, err := json.Marshal(ackFile{BootID: d.holderBootID, Acked: d.acked})
	if err != nil {
		return
	}
	tmp := d.ackPath() + ".tmp"
	if os.MkdirAll(filepath.Dir(tmp), 0o755) == nil &&
		os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, d.ackPath())
	}
}

// holderLoop attaches to the holder, replays, refreshes, and
// reattaches with backoff when the link drops. runs only in
// split mode.
func (d *Daemon) holderLoop(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		af := d.loadAcked()
		d.holderMu.Lock()
		d.acked = af.Acked
		d.holderBootID = af.BootID
		d.holderMu.Unlock()
		link, err := holder.Dial(ctx, d.cfg.HolderSocket, d.opts.Version,
			af.Acked, d.onHolderFrame)
		if err != nil {
			d.logf("holder: attach failed: %v (retry in %s)", err, backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		d.holderMu.Lock()
		d.link = link
		if link.Hello.HolderBootID != d.holderBootID {
			// new holder run: seq space reset
			d.holderBootID = link.Hello.HolderBootID
			d.acked = map[string]uint64{}
			d.saveAckedLocked()
		}
		d.holderMu.Unlock()
		d.logf("holder: attached boot=%s sessions=%d", link.Hello.HolderBootID, len(link.Hello.Sessions))
		for _, st := range link.Hello.Sessions {
			if sess := d.sessionFor(st.Account, st.Server); sess != nil {
				if rt, ok := sess.client.(*remoteTransport); ok {
					rt.applyState(st)
				}
			}
		}
		// push desired state, then NAMES/TOPIC refresh; replay
		// frames are already flowing through onHolderFrame.
		for _, sess := range d.sessions() {
			enabled := sess.enabled()
			link.SetAccount(sess.userName(), sess.serverLabel(), &enabled, sess.cfg.IRCChannels)
			link.Refresh(sess.userName(), sess.serverLabel())
		}
		if d.apiServer != nil {
			d.apiServer.PublishStatus()
		}
		link.WaitClosed(ctx)
		link.Close() // brain exit must detach, else holder buffers to a dead brain
		d.holderMu.Lock()
		d.saveAckedLocked()
		if d.link == link {
			d.link = nil
		}
		d.holderMu.Unlock()
		for _, sess := range d.sessions() {
			if rt, ok := sess.client.(*remoteTransport); ok {
				rt.mu.Lock()
				rt.connected, rt.registered = false, false
				rt.mu.Unlock()
			}
		}
		if ctx.Err() == nil {
			d.logf("holder: link dropped; reattaching (irc stays up holder-side)")
		}
	}
}

func (d *Daemon) onHolderFrame(f holder.Frame) {
	switch f.Type {
	case "line":
		sess := d.sessionFor(f.Account, f.Server)
		if sess == nil {
			return
		}
		ev := irc.ParseLine(f.Raw)
		if ev != nil {
			ev.TS = f.TSRecv
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d",
				d.holderBootID, f.Account, f.Server, f.Seq)))
			ev.ID = "holder-" + hex.EncodeToString(sum[:8])
			// names staging reset on refresh replies: first 353
			// for a channel after attach starts a fresh stage.
			if ev.Type == "names" {
				sess.stateMu.Lock()
				if sess.namesRefreshPending(ev.Channel) {
					sess.state.NamesBegin(ev.Channel)
				}
				sess.stateMu.Unlock()
			}
			_ = sess.HandleEvent(ev)
		}
		key := holder.Key(f.Account, f.Server)
		d.holderMu.Lock()
		if f.Seq > d.acked[key] {
			d.acked[key] = f.Seq
		}
		// persist watermark batched: every 32 lines
		if f.Seq%32 == 0 {
			d.saveAckedLocked()
		}
		link := d.link
		d.holderMu.Unlock()
		if link != nil && f.Seq%16 == 0 {
			link.Ack(f.Account, f.Server, f.Seq)
		}
	case "gap":
		d.logf("holder: GAP %s@%s seq %d-%d dropped=%d (brain was down past buffer; membership refresh heals, messages in gap are lost)",
			f.Account, f.Server, f.FromSeq, f.ToSeq, f.Dropped)
	case "state":
		if f.State != nil {
			if sess := d.sessionFor(f.Account, f.Server); sess != nil {
				if rt, ok := sess.client.(*remoteTransport); ok {
					rt.applyState(*f.State)
				}
			}
			if d.apiServer != nil {
				d.apiServer.PublishStatus()
			}
		}
	case "pong":
	case "error":
		d.logf("holder: error frame: %s", f.Error)
	default:
		d.logf("holder: unknown frame %q dropped", f.Type)
	}
}

// namesRefreshPending: true once per channel per attach.
// caller holds stateMu.
func (d *Daemon) namesRefreshPending(channel string) bool {
	if d.namesPending == nil {
		d.namesPending = map[string]bool{}
	}
	if d.namesPending[channel] {
		return false
	}
	d.namesPending[channel] = true
	return true
}

var _ = strings.TrimSpace
