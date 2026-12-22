package daemon

// uniform account sessions: every (account, server) session is
// built by newSession from its account config, coordinator
// session included (daemon.go New). sessions share, on the
// coordinator: api server, outbox journal, sent-ledger.
// supervisor goroutines are per-session. kv ingest/outbox
// attach only to kv_bridge accounts.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiclient"
	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/channelstate"
	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/irc"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
	"github.com/casuconsulto/bownser/go/internal/sentledger"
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
	return append([]*Daemon{root}, root.others...)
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
// the legacy alias for the default account) to its session.
func (d *Daemon) resolveConversation(id string) (*Daemon, string, error) {
	for _, sess := range d.sessions() {
		if channel, err := sess.parseConversation(id); err == nil {
			return sess, channel, nil
		}
	}
	return nil, "", fmt.Errorf("unknown conversation %q", id)
}

// noopAPI is a non-kv-bridge session's kv surface.
type noopAPI struct{}

func (noopAPI) Ingest([]*irc.Event, map[string][]channelstate.User, *irc.Status) bool {
	return true
}
func (noopAPI) GetOutboxWait(int) ([]apiclient.OutboxItem, bool) { return nil, true }
func (noopAPI) Ack([]string) bool                                { return true }

// buildSessions constructs every session except the
// coordinator's own (already built in New through the same
// initSession path).
func (d *Daemon) buildSessions(accounts []config.UserConfig, rootUser, rootServer string) {
	kvBridges := 0
	for _, sess := range d.sessions() {
		if sess.kvBridge() {
			kvBridges++
		}
	}
	for _, account := range accounts {
		for _, srv := range account.Servers {
			if account.Name == rootUser && srv.Name == rootServer {
				continue
			}
			sess := d.newSession(account, srv)
			d.others = append(d.others, sess)
			if sess.kvBridge() {
				kvBridges++
			}
		}
	}
	if kvBridges > 1 {
		d.logf("accounts: %d kv_bridge accounts share one kv namespace; expected at most one", kvBridges)
	}
	for _, sess := range d.sessions() {
		state := "enabled"
		if !sess.enabled() {
			state = "disabled by config (no connection)"
		}
		d.logf("account %s server %s nick %s channels %v admin=%v kv_bridge=%v: %s",
			sess.userName(), sess.serverLabel(), sess.cfg.IRCNick,
			sess.cfg.IRCChannels, sess.account.Admin, sess.kvBridge(), state)
	}
}

// newSession builds one session. the coordinator session in
// New goes through initSession identically; this constructor
// only adds coordinator linkage and shared pointers.
func (d *Daemon) newSession(account config.UserConfig, srv config.ServerConfig) *Daemon {
	base := d.cfg
	// daemon-level fields come from the coordinator config;
	// sessionConfig overrides the per-session ones. restore
	// daemon log dir base before deriving the namespace.
	base.LogDir = d.daemonLogDir
	cfg := sessionConfig(base, account, srv)
	prefix := "[" + account.Name + "@" + srv.Name + "] "
	baseLogf := d.logf
	logf := func(format string, args ...any) {
		baseLogf(prefix+format, args...)
	}
	sess := &Daemon{
		cfg: cfg, logf: logf, opts: d.opts,
		account: account, serverCfg: srv,
		sessionUser: account.Name, serverName: srv.Name,
		root: d, daemonLogDir: d.daemonLogDir,
		state:     channelstate.New(cfg.IRCNick),
		bufferCap: d.bufferCap,
		lastAct:   time.Now(),
		inFlight:  map[string]bool{},
		apiServer: d.apiServer,
		ledger:    d.ledger,
	}
	sess.enabledFlag.Store(account.Enabled())
	sess.initSession(Options{})
	return sess
}

// knownUsers lists account names, default first, deduped.
func (d *Daemon) knownUsers() []string {
	seen := map[string]bool{}
	var out []string
	add := func(u string) {
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	add(d.defaultUser())
	for _, sess := range d.sessions() {
		add(sess.userName())
	}
	for _, u := range d.rootDaemon().cfg.Accounts() {
		add(u.Name)
	}
	return out
}

func (d *Daemon) userTokens() map[string]string {
	out := map[string]string{}
	for _, u := range d.cfg.Accounts() {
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
		logDir := d.daemonLogDir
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
	// f34 on-send corpus append: same seam, own words only,
	// filtered/deduped inside. runs even without a ledger.
	if svc := d.rootDaemon().completeSvc; svc != nil {
		svc.Add(d.userName(), text)
	}
	if ledger == nil {
		return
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
// the archive service indexes the kv-bridge namespace; other
// accounts answer from their own ndjson namespace
// (childarchive.go) — never another account's rows.
type daemonArchive struct {
	root   *Daemon
	client apiserver.Archive
}

func (a daemonArchive) History(ctx context.Context, conversation string, beforeTS float64, hasBefore bool, limit int) (apiserver.Page, error) {
	sess, channel, err := a.root.resolveConversation(conversation)
	if err != nil {
		return apiserver.Page{}, apiserver.ErrUnknownConversation
	}
	if !sess.kvBridge() {
		return sess.childHistory(channel, beforeTS, hasBefore, limit), nil
	}
	if a.client == nil {
		return apiserver.Page{}, apiserver.ErrArchiveUnavailable
	}
	return a.client.History(ctx, conversation, beforeTS, hasBefore, limit)
}

func (a daemonArchive) Search(ctx context.Context, pred apiserver.SearchPredicate, conversation string, beforeTS float64, hasBefore bool, limit int) (apiserver.Page, error) {
	if conversation != "" {
		sess, channel, err := a.root.resolveConversation(conversation)
		if err != nil {
			return apiserver.Page{}, apiserver.ErrUnknownConversation
		}
		if !sess.kvBridge() {
			return sess.childSearch(pred, channel, beforeTS, hasBefore, limit), nil
		}
	}
	// unscoped search is the kv-bridge archive (apiserver
	// restricts it to admin/machine).
	if a.client == nil {
		return apiserver.Page{}, apiserver.ErrArchiveUnavailable
	}
	return a.client.Search(ctx, pred, conversation, beforeTS, hasBefore, limit)
}

func (a daemonArchive) Health(ctx context.Context) (map[string]any, error) {
	if a.client == nil {
		return nil, apiserver.ErrArchiveUnavailable
	}
	return a.client.Health(ctx)
}
