package daemon

// f27 multi-user model: the primary Daemon is oz's session on
// the legacy-config server (user one, migrated not duplicated);
// each additional (user, server) from the users file is a child
// Daemon session with its own irc client, channel state, burst
// manager, send queue, recent ring, ui list, whois waits, and
// archive namespace (logs/users/<user>/<server>/). shared, on
// the root: api server, outbox journal, sent-ledger. supervisor
// goroutines are per-session, so one user's reconnect storm
// never stalls another's socket; the only shared locks are the
// journal/ledger append mutexes (fsync-length).
//
// kv ingest/outbox + heartbeat stay primary-only: kv is oz's
// rollback transport, and a second user's traffic must never
// enter oz's kv namespace. child events publish to ws (targeted
// by conversation owner in apiserver) + child ndjson only.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ozmos343/bownser/go/internal/apiclient"
	"github.com/ozmos343/bownser/go/internal/apiserver"
	"github.com/ozmos343/bownser/go/internal/archive"
	"github.com/ozmos343/bownser/go/internal/channelstate"
	"github.com/ozmos343/bownser/go/internal/config"
	"github.com/ozmos343/bownser/go/internal/irc"
	"github.com/ozmos343/bownser/go/internal/sendqueue"
	"github.com/ozmos343/bownser/go/internal/sentledger"
)

var errForbiddenConversation = errors.New("forbidden: conversation belongs to another user")

func (d *Daemon) rootDaemon() *Daemon {
	if d.root != nil {
		return d.root
	}
	return d
}

// serverLabel is the namespace segment for this session.
func (d *Daemon) serverLabel() string {
	if d.serverName != "" {
		return d.serverName
	}
	return d.cfg.IRCServer
}

func (d *Daemon) sessions() []*Daemon {
	root := d.rootDaemon()
	return append([]*Daemon{root}, root.children...)
}

func (d *Daemon) sessionFor(user, server string) *Daemon {
	for _, sess := range d.sessions() {
		if sess.userName() == user &&
			(server == "" || sess.serverLabel() == server) {
			return sess
		}
	}
	return nil
}

// resolveConversation maps a conversation id (final shape, or
// the pre-f27 alias for the primary session) to its session.
func (d *Daemon) resolveConversation(id string) (*Daemon, string, error) {
	for _, sess := range d.sessions() {
		if channel, err := sess.parseConversation(id); err == nil {
			return sess, channel, nil
		}
	}
	return nil, "", fmt.Errorf("unknown conversation %q", id)
}

// noopAPI is a child session's kv surface: children never ingest
// to or poll oz's kv namespace.
type noopAPI struct{}

func (noopAPI) Ingest([]*irc.Event, map[string][]channelstate.User, *irc.Status) bool {
	return true
}
func (noopAPI) GetOutbox() ([]apiclient.OutboxItem, bool) { return nil, true }
func (noopAPI) Ack([]string) bool                         { return true }

// buildChildren constructs child sessions from cfg.Users. called
// once from New, after the root api server + journal + ledger
// exist so children share them.
func (d *Daemon) buildChildren() {
	if d.cfg.UsersLoadErr != "" {
		d.logf("users file: %s (continuing with %s only)",
			d.cfg.UsersLoadErr, d.primaryUser())
	}
	for _, user := range d.cfg.Users {
		for _, srv := range user.Servers {
			if user.Name == d.primaryUser() && srv.Name == d.cfg.IRCServer {
				continue // legacy env config is this session
			}
			d.children = append(d.children, d.newChild(user, srv))
		}
	}
	for _, child := range d.children {
		state := "enabled"
		if !child.enabled() {
			state = "disabled by config (no connection)"
		}
		d.logf("user %s server %s nick %s channels %v: %s",
			child.userName(), child.serverLabel(), child.cfg.IRCNick,
			child.cfg.IRCChannels, state)
	}
}

func (d *Daemon) newChild(user config.UserConfig, srv config.ServerConfig) *Daemon {
	cfg := d.cfg
	cfg.IRCServer = srv.Host
	cfg.IRCPort = srv.Port
	cfg.IRCTLS = srv.TLSEnabled()
	cfg.IRCNick = srv.Nick
	cfg.IRCUser = srv.User
	cfg.IRCRealname = srv.Realname
	cfg.IRCSASLUser = srv.SASLUser
	cfg.IRCSASLPass = srv.SASLPass
	cfg.IRCChannels = srv.Channels
	logDir := d.cfg.LogDir
	if logDir == "" {
		logDir = "logs"
	}
	cfg.LogDir = filepath.Join(logDir, "users", user.Name, srv.Name)
	cfg.ArtModelShadowLogPath = filepath.Join(cfg.LogDir, "art-model-shadow.ndjson")
	cfg.APIListenAddr = ""
	cfg.Users = nil

	prefix := "[" + user.Name + "@" + srv.Name + "] "
	baseLogf := d.logf
	logf := func(format string, args ...any) {
		baseLogf(prefix+format, args...)
	}
	child := &Daemon{
		cfg: cfg, logf: logf, opts: d.opts,
		sessionUser: user.Name, serverName: srv.Name,
		isChild: true, root: d,
		api: noopAPI{}, outbox: noopAPI{},
		state:     channelstate.New(cfg.IRCNick),
		bufferCap: d.bufferCap,
		lastAct:   time.Now(),
		inFlight:  map[string]bool{},
		apiServer: d.apiServer,
		ledger:    d.ledger,
		ai:        d.ai, aiCtx: d.aiCtx, aiCancel: d.aiCancel,
	}
	child.client = irc.NewClient(irc.ClientConfig{
		Server: cfg.IRCServer, Port: cfg.IRCPort, TLS: cfg.IRCTLS,
		Nick: cfg.IRCNick, User: cfg.IRCUser, Realname: cfg.IRCRealname,
		Channels: cfg.IRCChannels, SASLUser: cfg.IRCSASLUser,
		SASLPass: cfg.IRCSASLPass, NickServPass: srv.NickServPass,
		// f28: child identities are strict — no alt nick, no
		// unidentified join (oz primary keeps legacy behavior).
		StrictNick: true,
		OnEvent:    child.HandleEvent, Logf: logf,
	})
	child.enabledFlag.Store(user.Enabled())
	child.connectedFn = child.client.IsConnected
	child.burst = child.newBurst()
	child.initSendQueue()
	child.ndjson = archive.NewNdjsonLogger(cfg.LogDir,
		archive.Options{Logf: logf})
	child.loadUIConversations()
	return child
}

// knownUsers lists session users, primary first, deduped.
func (d *Daemon) knownUsers() []string {
	seen := map[string]bool{}
	var out []string
	for _, sess := range d.sessions() {
		if u := sess.userName(); !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	// users with config but no server session still authenticate
	for _, u := range d.cfg.Users {
		if !seen[u.Name] {
			seen[u.Name] = true
			out = append(out, u.Name)
		}
	}
	return out
}

func (d *Daemon) userTokens() map[string]string {
	out := map[string]string{}
	for _, u := range d.cfg.Users {
		if u.APIToken != "" {
			out[u.Name] = u.APIToken
		}
	}
	return out
}

// openLedger wires f33. failure/disabled logs loudly and sends
// continue (a wedged send path is worse), but the log names the
// missing proof instead of pretending.
func (d *Daemon) openLedger() {
	dir := d.cfg.LedgerDir
	if dir == "off" {
		d.logf("sent-ledger disabled (BOWNSER_LEDGER_DIR=off); " +
			"sends will not be ledgered")
		return
	}
	if dir == "" {
		logDir := d.cfg.LogDir
		if logDir == "" {
			logDir = "logs"
		}
		dir = filepath.Join(logDir, "sent-ledger")
	}
	ledger, err := sentledger.Open(dir, sentledger.Options{
		MaxBytes: int64(d.cfg.LedgerMaxBytes),
	})
	if err != nil {
		d.logf("sent-ledger: open %s failed: %v; continuing "+
			"WITHOUT ledger (sends unproven)", dir, err)
		return
	}
	d.ledger = ledger
}

// handleSentLedger is the f33 ack-seam write: sendqueue calls it
// when every line reached the wire, before the transport ack.
// message sends only; control lines are not things said. a
// /quote raw privmsg/notice is a thing said and records.
func (d *Daemon) handleSentLedger(msg sendqueue.Message) {
	ledger := d.rootDaemon().ledger
	if ledger == nil {
		return
	}
	channel, text := msg.Channel, msg.Text
	switch msg.Kind {
	case "privmsg", "message", "action", "notice", "":
	default:
		if msg.Kind != "raw" {
			return
		}
		target, body, ok := parseRawPrivmsg(msg.Text)
		if !ok {
			return
		}
		channel, text = target, body
	}
	source := msg.Source
	if source == "" {
		source = "command" // derived (np/ai) or hook-generated
	}
	_, err := ledger.Append(sentledger.Record{
		TS:       float64(time.Now().UnixNano()) / 1e9,
		User:     d.userName(),
		Server:   d.serverLabel(),
		Channel:  channel,
		Text:     text,
		Source:   source,
		OutboxID: msg.ID,
	})
	if err != nil {
		d.logf("sent-ledger: append failed for %s %s: %v "+
			"(send happened, proof missing)", d.userName(), channel, err)
	}
}

func parseRawPrivmsg(line string) (target, text string, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return "", "", false
	}
	cmd := strings.ToUpper(fields[0])
	if cmd != "PRIVMSG" && cmd != "NOTICE" {
		return "", "", false
	}
	rest := strings.TrimSpace(line[len(fields[0]):])
	target, body, found := strings.Cut(rest, " ")
	if !found {
		return "", "", false
	}
	return target, strings.TrimPrefix(strings.TrimSpace(body), ":"), true
}

// daemonArchive scopes history/search by conversation owner:
// the python archive service indexes the primary namespace;
// child users answer from their own ndjson namespace (f29,
// childarchive.go) — never oz's rows, never empty-page lies.
type daemonArchive struct {
	root   *Daemon
	client apiserver.Archive
}

func (a daemonArchive) History(ctx context.Context, conversation string, beforeTS float64, hasBefore bool, limit int) (apiserver.Page, error) {
	sess, channel, err := a.root.resolveConversation(conversation)
	if err != nil {
		return apiserver.Page{}, apiserver.ErrUnknownConversation
	}
	if sess.isChild {
		return sess.childHistory(channel, beforeTS, hasBefore, limit), nil
	}
	if a.client == nil {
		return apiserver.Page{}, apiserver.ErrArchiveUnavailable
	}
	return a.client.History(ctx, conversation, beforeTS, hasBefore, limit)
}

func (a daemonArchive) Search(ctx context.Context, q, conversation string, beforeTS float64, hasBefore bool, limit int) (apiserver.Page, error) {
	if conversation != "" {
		sess, channel, err := a.root.resolveConversation(conversation)
		if err != nil {
			return apiserver.Page{}, apiserver.ErrUnknownConversation
		}
		if sess.isChild {
			return sess.childSearch(q, channel, beforeTS, hasBefore, limit), nil
		}
	}
	// unscoped search is the primary archive (apiserver restricts
	// it to primary/machine; a child user's unscoped search is
	// refused there, never answered from oz's namespace).
	if a.client == nil {
		return apiserver.Page{}, apiserver.ErrArchiveUnavailable
	}
	return a.client.Search(ctx, q, conversation, beforeTS, hasBefore, limit)
}

func (a daemonArchive) Health(ctx context.Context) (map[string]any, error) {
	if a.client == nil {
		return nil, apiserver.ErrArchiveUnavailable
	}
	return a.client.Health(ctx)
}
