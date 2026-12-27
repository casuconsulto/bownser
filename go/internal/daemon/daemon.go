// package daemon wires the pipeline: supervisor + irc client +
// channel state + burst + ingest + outbox + archive + shutdown,
// ported from bouncer/daemon.py. f6 lands the inbound half here;
// outbox/send (f7), archive (f9), and start/stop (f10) join it.
package daemon

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiclient"
	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/archive"
	"github.com/casuconsulto/bownser/go/internal/burst"
	"github.com/casuconsulto/bownser/go/internal/channelstate"
	"github.com/casuconsulto/bownser/go/internal/complete"
	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/holder"
	"github.com/casuconsulto/bownser/go/internal/irc"
	"github.com/casuconsulto/bownser/go/internal/outboxstore"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
	"github.com/casuconsulto/bownser/go/internal/sentledger"
	"github.com/casuconsulto/bownser/go/internal/statestore"
)

// API is the hardchats api surface the daemon uses. the real
// implementation is apiclient.Client; tests inject fakes. ingest
// and outbox are separate instances (separate connections) so a
// slow ingest post never queues ahead of an outbox poll.
type API interface {
	Ingest(events []*irc.Event, users map[string][]channelstate.User, status *irc.Status) bool
	GetOutboxWait(waitSec int) ([]apiclient.OutboxItem, bool)
	Ack(ids []string) bool
}

type Options struct {
	Config    config.Config
	API       API // nil = real client from config
	OutboxAPI API // nil = real client from config
	Logf      func(format string, args ...any)

	// Intercept is an extra slash-command hook in the outbox
	// loop, called for privmsg/message kind items after the
	// built-in /np check and before the /ai shim (f30);
	// returning true consumes the item: it is marked in-flight
	// and the hook owns acking it via the supplied ack func
	// (which also clears in-flight). nil = no extra hook.
	Intercept func(mid, channel, text string, ack func()) bool

	// NowPlayingFetch overrides the /np endpoint fetch (tests).
	NowPlayingFetch func() (map[string]any, error)

	// Version is the build stamp (main's -ldflags versionString)
	// surfaced in /status + /health; empty in tests/dev.
	Version string
}

// Daemon is the coordinator plus one session. every account
// session (this one and d.others) is built by the same
// newSession path from its account config; the coordinator
// additionally owns shared api server, outbox journal, and
// sent-ledger. account differences are config values (admin,
// kv_bridge, strict_nick), never session kinds.
type Daemon struct {
	cfg config.Config
	// account/serverCfg identify this session.
	account     config.UserConfig
	serverCfg   config.ServerConfig
	sessionUser string
	serverName  string
	// enabledFlag: kill-switch state; atomic because
	// api/status/supervisor read it concurrently with flips.
	enabledFlag atomic.Bool
	// per-session supervisor context + cancel, guarded by
	// lifeMu. nil cancel = not running.
	lifeMu       sync.Mutex
	sessCancel   context.CancelFunc
	root         *Daemon // coordinator; nil = self
	daemonLogDir string  // shared journal/ledger base
	others       []*Daemon
	ledger       *sentledger.Ledger
	completeSvc  *complete.Service // f34, coordinator only
	api          API
	outbox       API
	logf         func(format string, args ...any)
	opts         Options

	apiServer *apiserver.Server
	// persistent outbox journal; nil = disabled/unavailable
	// (in-memory behavior, logged at startup)
	outboxStore *outboxstore.Store
	client      transport
	state       *channelstate.State
	burst       *burst.Manager
	sendQueue   *sendqueue.Queue
	ndjson      *archive.NdjsonLogger
	drive       *archive.DriveArchiver

	// ingest buffer: bounded, drop-oldest
	bufferMu  sync.Mutex
	buffer    []*irc.Event
	bufferCap int

	stateMu     sync.Mutex
	usersDirty  bool
	usersGen    int // dirty generation; see FlushIngest
	lastActMu   sync.Mutex
	lastAct     time.Time
	connectedFn func() bool // test seam; default client.IsConnected

	inFlightMu sync.Mutex
	inFlight   map[string]bool

	recentMu   sync.Mutex
	recent     map[string][]*irc.Event
	uiMu       sync.Mutex
	uiConvs    map[string]bool
	cmdMu      sync.Mutex
	whoisWaits map[string]whoisWait
	awayWait   whoisWait

	// split mode (holder/brain): coordinator link + ack state
	holderMu      sync.Mutex
	link          *holder.Link
	acked         map[string]uint64
	holderBootID  string
	sendSeq       uint64
	brainStopping atomic.Bool
	namesPending  map[string]bool

	runningMu sync.Mutex
	running   bool
	cancel    context.CancelFunc
	runCtx    context.Context // coordinator ctx while running
	wg        sync.WaitGroup
}

// defaultUser is the account legacy ids/defaults resolve to.
func (d *Daemon) defaultUser() string {
	return d.rootDaemon().cfg.DefaultAccountName()
}

// isAdminUser reports the admin role for an account name.
func (d *Daemon) isAdminUser(name string) bool {
	return d.rootDaemon().cfg.IsAdmin(name)
}

// kvBridge reports whether this session opted into the legacy
// kv surfaces (ingest/outbox/shim/np).
func (d *Daemon) kvBridge() bool { return d.account.KVBridge }

// userName is this session's account name.
func (d *Daemon) userName() string {
	if d.sessionUser != "" {
		return d.sessionUser
	}
	return d.defaultUser()
}

// sessionConfig derives a session's config from daemon config
// plus its account/server entry. one path for every account.
func sessionConfig(base config.Config, account config.UserConfig, srv config.ServerConfig) config.Config {
	cfg := base
	cfg.IRCServer = srv.Host
	cfg.IRCPort = srv.Port
	cfg.IRCTLS = srv.TLSEnabled()
	cfg.IRCNick = srv.Nick
	cfg.IRCUser = srv.User
	cfg.IRCRealname = srv.Realname
	cfg.IRCSASLUser = srv.SASLUser
	cfg.IRCSASLPass = srv.SASLPass
	cfg.IRCChannels = append([]string(nil), srv.Channels...)
	logDir := base.LogDir
	if logDir == "" {
		logDir = "logs"
	}
	if srv.LogDir != "" {
		cfg.LogDir = srv.LogDir
	} else {
		cfg.LogDir = filepath.Join(logDir, "users", account.Name, srv.Name)
	}
	cfg.ArtModelShadowLogPath = filepath.Join(cfg.LogDir, "art-model-shadow.ndjson")
	return cfg
}

func New(opts Options) *Daemon {
	cfg := opts.Config
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	accounts := cfg.Accounts()
	if cfg.UsersLoadErr != "" {
		logf("users file: %s (continuing with %d account(s))",
			cfg.UsersLoadErr, len(accounts))
	}
	if cfg.LegacySynthesized() {
		logf("accounts: legacy env irc keys synthesized account %q (migration; add it to the users file to cut over)",
			cfg.LegacyAccountName())
	}
	// coordinator session: default account's first server, else
	// first account, else a placeholder so the api still serves.
	var rootAccount config.UserConfig
	var rootServer config.ServerConfig
	found := false
	for _, u := range accounts {
		if u.Name == cfg.DefaultAccountName() && len(u.Servers) > 0 {
			rootAccount, rootServer, found = u, u.Servers[0], true
			break
		}
	}
	if !found {
		for _, u := range accounts {
			if len(u.Servers) > 0 {
				rootAccount, rootServer, found = u, u.Servers[0], true
				break
			}
		}
	}
	if !found {
		rootAccount = config.UserConfig{Name: cfg.DefaultAccountName(), Admin: true, KVBridge: true}
		rootServer = config.ServerConfig{
			Name: cfg.IRCServer, Host: cfg.IRCServer, Port: cfg.IRCPort,
			Nick: cfg.IRCNick, User: cfg.IRCUser, Realname: cfg.IRCRealname,
			SASLUser: cfg.IRCSASLUser, SASLPass: cfg.IRCSASLPass,
			LogDir: cfg.LogDir, Channels: cfg.IRCChannels,
		}
		if rootServer.Port == 0 {
			rootServer.Port = 6697
		}
		logf("accounts: no account sessions configured; api-only placeholder for %q", rootAccount.Name)
	}
	scfg := sessionConfig(cfg, rootAccount, rootServer)
	d := &Daemon{
		cfg:         scfg,
		account:     rootAccount,
		serverCfg:   rootServer,
		sessionUser: rootAccount.Name,
		serverName:  rootServer.Name,
		logf:        logf,
		opts:        opts,
		state:       channelstate.New(scfg.IRCNick),
		bufferCap:   cfg.MaxIngestBufferSize,
		lastAct:     time.Now(),
		inFlight:    map[string]bool{},
	}
	d.enabledFlag.Store(rootAccount.Enabled())
	if d.bufferCap <= 0 {
		d.bufferCap = 5000
	}
	// shared journal/ledger live at daemon log dir, not the
	// session namespace.
	d.daemonLogDir = cfg.LogDir
	d.openOutboxStore()
	d.openLedger()
	d.openComplete(cfg, accounts)
	d.initSession(opts)
	// api server exists from construction so publish points
	// never nil-check transport state; listener starts only
	// when configured (startAPI).
	var adminUsers []string
	for _, u := range accounts {
		if u.Admin {
			adminUsers = append(adminUsers, u.Name)
		}
	}
	d.apiServer = apiserver.New(apiserver.Options{
		PasscodeHash:    cfg.APIPasscodeHash,
		Secret:          cfg.APISessionSecret,
		MachineToken:    cfg.APIMachineToken,
		MCPToken:        cfg.APIMCPToken,
		TrustProxy:      cfg.APITrustProxy,
		State:           d,
		OnCommand:       d.handlePubsubCommand,
		OnUserState:     d.SetUserEnabled,
		InitialMarkRead: d.initialMarkRead(),
		OnMarkRead:      d.handleMarkRead,
		Archive: daemonArchive{root: d, client: apiserver.NewArchiveClient(
			cfg.ArchiveBase, cfg.ArchiveToken, d.archiveResolve)},
		UserTokens:    d.userTokens(),
		AdminUsers:    adminUsers,
		DefaultUser:   cfg.DefaultAccountName(),
		DefaultServer: rootServer.Name,
		MCPUser:       cfg.MCPAccountName(),
		SessionUser:   cfg.PasscodeAccountName(),
		KnownUsers:    d.knownUsers(),
		Ledger:        d.ledger,
		Complete:      d.completeSvc,
		StateStore:    d.openStateStore(cfg),
		PasskeyFile:   cfg.PasskeyRegistryPath(),
		PasskeyRPID:   cfg.PasskeyRPID,
		PasskeyOrigin: cfg.PasskeyOrigin,
		Logf:          logf,
	})
	d.buildSessions(accounts, rootAccount.Name, rootServer.Name)
	d.apiServer.SetKnownUsers(d.knownUsers())
	return d
}

// initSession wires one session's client/burst/queue/archive/
// ui list. same path for every account; coordinator session
// included. kv surfaces attach only to kv_bridge accounts.
func (d *Daemon) initSession(opts Options) {
	cfg := d.cfg
	if d.kvBridge() {
		d.api = opts.API
		if d.api == nil {
			d.api = apiclient.New(cfg.BouncerAPIBase, cfg.BouncerAPIToken,
				apiclient.Options{Logf: d.logf})
		}
		d.outbox = opts.OutboxAPI
		if d.outbox == nil {
			// outbox client timeout must exceed the 25s
			// long-poll hold (outboxLongPollSec) plus slack.
			d.outbox = apiclient.New(cfg.BouncerAPIBase, cfg.BouncerAPIToken,
				apiclient.Options{Logf: d.logf, Timeout: 40 * time.Second})
		}
	} else {
		d.api = noopAPI{}
		d.outbox = noopAPI{}
	}
	if cfg.HolderSocket != "" {
		// split mode: holder owns the socket; this session is
		// a remote view. pacing is holder-side.
		d.client = &remoteTransport{sess: d, nick: cfg.IRCNick}
	} else {
		d.client = irc.NewClient(irc.ClientConfig{
			Server:       cfg.IRCServer,
			Port:         cfg.IRCPort,
			TLS:          cfg.IRCTLS,
			Nick:         cfg.IRCNick,
			User:         cfg.IRCUser,
			Realname:     cfg.IRCRealname,
			Channels:     cfg.IRCChannels,
			SASLUser:     cfg.IRCSASLUser,
			SASLPass:     cfg.IRCSASLPass,
			NickServPass: d.serverCfg.NickServPass,
			StrictNick:   d.serverCfg.StrictNickEnabled(),
			OnEvent:      d.HandleEvent,
			Logf:         d.logf,
		})
	}
	d.connectedFn = d.client.IsConnected
	d.burst = d.newBurst()
	d.initSendQueue()
	d.initArchive()
	d.loadUIConversations()
}

// archiveResolve maps a kv-bridge conversation id (final or
// alias) to the archive service channel key.
func (d *Daemon) archiveResolve(conversation string) (string, error) {
	sess, channel, err := d.resolveConversation(conversation)
	if err != nil {
		return "", err
	}
	if !sess.kvBridge() {
		return "", fmt.Errorf("unknown conversation %q", conversation)
	}
	return channel, nil
}

func (d *Daemon) newBurst() *burst.Manager {
	return burst.NewManager(burst.Options{
		Emit:           d.appendToIngest,
		Window:         time.Duration(d.cfg.BurstWindowSec * float64(time.Second)),
		Enabled:        d.cfg.BurstDetectionEnabled,
		MaxBurstSize:   d.cfg.BurstMaxSize,
		ShadowEnabled:  d.cfg.ArtModelShadowEnabled,
		ShadowLogPath:  d.cfg.ArtModelShadowLogPath,
		ShadowMaxBytes: int64(d.cfg.ArtModelShadowMaxBytes),
		Logf:           d.logf,
	})
}

// newBurstForTest swaps in a fast-window burst manager (the python
// integration test mutates window_sec the same way).
func newBurstForTest(d *Daemon, window time.Duration) *burst.Manager {
	return burst.NewManager(burst.Options{
		Emit:    d.appendToIngest,
		Window:  window,
		Enabled: true,
		Logf:    d.logf,
	})
}

func (d *Daemon) touchActivity() {
	d.lastActMu.Lock()
	d.lastAct = time.Now()
	d.lastActMu.Unlock()
}

func (d *Daemon) lastActivity() time.Time {
	d.lastActMu.Lock()
	defer d.lastActMu.Unlock()
	return d.lastAct
}

// HandleEvent is _handle_irc_event: activity, membership, dm
// tagging, prefix stamp, ndjson, names short-circuit, burst.
func (d *Daemon) HandleEvent(ev *irc.Event) error {
	if ev.Type == "numeric" {
		return nilOrErr(d.handleNumeric(ev))
	}
	if ev.Type == "privmsg" || ev.Type == "action" || ev.Type == "notice" {
		d.touchActivity()
		// inbound dm opens a ui conversation (kv ingest parity;
		// service notices excluded — see conversationForEvent)
		if ev.Type != "notice" && ev.Channel == "" && nickRe.MatchString(ev.Nick) &&
			!strings.EqualFold(ev.Nick, d.client.Nick()) {
			d.uiConvAdd(ev.Nick)
		}
	}
	if ev.Type == "nick" && strings.EqualFold(ev.Nick, d.client.Nick()) {
		// own nick changed (/nick or server): track it so status,
		// echoes, and self-detection stay true.
		newNick := ev.Target
		if newNick == "" {
			newNick = ev.Text
		}
		if newNick != "" {
			d.client.SetNick(newNick)
			if d.apiServer != nil {
				d.apiServer.PublishStatus()
			}
		}
	}

	// quit/nick carry no channel: capture membership before the
	// state update removes/renames the nick, so the event can
	// fan out one row per channel below. channel-less, it was
	// dropped by kv normalize and skipped by ws/recent/archive
	// history — joins showed, departures never did.
	var fanout []string
	if (ev.Type == "quit" || ev.Type == "nick") && ev.Channel == "" && ev.Nick != "" {
		d.stateMu.Lock()
		fanout = d.state.ChannelsFor(ev.Nick)
		d.stateMu.Unlock()
	}

	d.stateMu.Lock()
	d.state.SelfNick = d.client.Nick()
	changed := d.state.ProcessEvent(ev)
	if changed {
		d.usersDirty = true
		d.usersGen++
	}
	d.stateMu.Unlock()
	if changed {
		channel := ev.Channel
		if channel == "" {
			channel = "-"
		}
		d.logf("users %s changed: %s %s %s",
			channel, ev.Type, ev.Nick, strings.TrimSpace(ev.Text))
		d.publishUsers(ev.Channel)
	}

	// topic (332) replies are state only: no ndjson, no row.
	// names still log to ndjson (archive importer drops them).
	if ev.Type == "topic" {
		if reply, _ := ev.Extra["topic_reply"].(bool); reply {
			return nil
		}
	}

	if len(fanout) > 0 {
		for _, ch := range fanout {
			clone := *ev
			clone.Channel = ch
			clone.ID = ev.ID + "@" + ch
			d.logNDJSON(&clone)
			d.burst.IngestEvent(&clone)
		}
		return nil
	}

	// ndjson append: the enriched event, names included, so the
	// cold log matches what the ui shows
	d.logNDJSON(ev)

	// names replies are state only, never log lines
	if ev.Type == "names" || ev.Type == "names_end" {
		return nil
	}

	d.burst.IngestEvent(ev)
	return nil
}

// appendToIngest is _append_to_ingest_buffer: art summaries also
// go to ndjson (with art_ids), art_ids stripped from the ingest
// copy, buffer bounded
// drop-oldest with a warning per drop.
func (d *Daemon) appendToIngest(events []*irc.Event) {
	if len(events) == 0 {
		return
	}
	ingestEvents := make([]*irc.Event, 0, len(events))
	for _, ev := range events {
		if len(ev.ArtLines) > 0 {
			// summary to ndjson with art_ids, so the archive
			// importer can collapse its index to the summary
			// while the log keeps every raw line
			d.logNDJSON(ev)
		}
		if ev.ArtIDs != nil {
			clone := *ev
			clone.ArtIDs = nil
			ev = &clone
		}
		ingestEvents = append(ingestEvents, ev)
		if conv := conversationForEvent(ev); conv != "" {
			d.recordRecent(conv, ev)
		}
		d.publishEvent(ev)
	}
	if !d.kvBridge() {
		return // only kv_bridge accounts enter the kv namespace
	}
	d.bufferMu.Lock()
	for _, ev := range ingestEvents {
		if len(d.buffer) >= d.bufferCap {
			d.logf("Ingest buffer reached max capacity (%d); oldest event dropped",
				d.cfg.MaxIngestBufferSize)
			d.buffer = d.buffer[1:]
		}
		d.buffer = append(d.buffer, ev)
	}
	d.bufferMu.Unlock()
}

func (d *Daemon) bufferLen() int {
	d.bufferMu.Lock()
	defer d.bufferMu.Unlock()
	return len(d.buffer)
}

func (d *Daemon) bufferEvents() []*irc.Event {
	d.bufferMu.Lock()
	defer d.bufferMu.Unlock()
	return append([]*irc.Event(nil), d.buffer...)
}

func (d *Daemon) bufferIDs() []string {
	events := d.bufferEvents()
	ids := make([]string, len(events))
	for i, ev := range events {
		ids[i] = ev.ID
	}
	return ids
}

// FlushIngest is flush_ingest_buffer: up to 200 events plus the
// users snapshot when dirty; failure re-queues the batch at the
// front and keeps the snapshot dirty.
func (d *Daemon) FlushIngest() {
	if d.cfg.KVIngestDisabled {
		// kv ingest off (vercel-exit): drop the buffer instead
		// of posting; ws/recent/archive are the live surfaces.
		d.bufferMu.Lock()
		d.buffer = nil
		d.bufferMu.Unlock()
		d.stateMu.Lock()
		d.usersDirty = false
		d.stateMu.Unlock()
		return
	}
	var batch []*irc.Event
	var users map[string][]channelstate.User
	gen := 0

	d.bufferMu.Lock()
	d.stateMu.Lock()
	if len(d.buffer) == 0 && !d.usersDirty {
		d.stateMu.Unlock()
		d.bufferMu.Unlock()
		return
	}
	n := min(200, len(d.buffer))
	batch = append(batch, d.buffer[:n]...)
	d.buffer = append([]*irc.Event(nil), d.buffer[n:]...)
	if d.usersDirty {
		users = d.state.SnapshotAll()
		gen = d.usersGen
	}
	d.stateMu.Unlock()
	d.bufferMu.Unlock()

	if len(batch) == 0 && users == nil {
		return
	}

	if !d.api.Ingest(batch, users, nil) {
		// re-queue at front, python deque appendleft semantics:
		// beyond cap the newest (rightmost) drops
		d.bufferMu.Lock()
		merged := append(append([]*irc.Event(nil), batch...), d.buffer...)
		if len(merged) > d.bufferCap {
			merged = merged[:d.bufferCap]
		}
		d.buffer = merged
		d.bufferMu.Unlock()
		d.logf("Ingest batch failed (%d events). Re-queued; buffer size now %d",
			len(batch), d.bufferLen())
		return
	}
	if users != nil {
		d.stateMu.Lock()
		// only clear if no newer membership change landed during
		// the post; python clears unconditionally and can lose
		// that snapshot — deliberate tiny divergence, race-only.
		if d.usersGen == gen {
			d.usersDirty = false
		}
		d.stateMu.Unlock()
	}
}

// flushLoop is _ingest_flush_loop: sleep first, flush, repeat.
// python lets non-cancel exceptions kill the task; go logs and
// continues (a dead flush loop is strictly worse).
func (d *Daemon) flushLoop(ctx context.Context) {
	interval := max(50*time.Millisecond,
		time.Duration(d.cfg.IngestFlushMS)*time.Millisecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.FlushIngest()
		}
	}
}

// heartbeatOnce posts the status-only heartbeat, gated on the irc
// socket being up so a disconnected daemon shows offline instead
// of heartbeating a lie.
func (d *Daemon) heartbeatOnce() {
	if !d.connectedFn() {
		return
	}
	if !d.cfg.KVIngestDisabled {
		d.api.Ingest(nil, nil, &irc.Status{
			Nick:   d.client.Nick(),
			Server: d.cfg.IRCServer,
		})
	}
	if d.apiServer != nil {
		d.apiServer.PublishStatus()
	}
}

func (d *Daemon) heartbeatLoop(ctx context.Context) {
	irc.HeartbeatLoop(ctx, irc.HeartbeatInterval, d.connectedFn,
		func() irc.Status {
			return irc.Status{Nick: d.client.Nick(), Server: d.cfg.IRCServer}
		},
		func(status irc.Status) error {
			if d.cfg.KVIngestDisabled {
				return nil
			}
			if !d.api.Ingest(nil, nil, &status) {
				return errHeartbeat
			}
			return nil
		}, d.logf)
}

var errHeartbeat = errorString("heartbeat ingest failed")

type errorString string

func (e errorString) Error() string { return string(e) }

// logNDJSON appends to the daily archive log, at python's call
// sites: every inbound event (names included), art summaries,
// outbound echoes.
func (d *Daemon) logNDJSON(ev *irc.Event) {
	if d.ndjson != nil {
		d.ndjson.LogEvent(ev)
	}
}

func (d *Daemon) initArchive() {
	d.ndjson = archive.NewNdjsonLogger(d.cfg.LogDir, archive.Options{Logf: d.logf})
	if d.cfg.ArchiveToDrive && d.root == nil {
		d.drive = archive.NewDriveArchiver(archive.DriveOptions{
			LogDir:            d.cfg.LogDir,
			FlushInterval:     time.Duration(d.cfg.ArchiveFlushIntervalSec) * time.Second,
			FolderID:          d.cfg.DriveFolderID,
			ServiceAccountKey: d.cfg.GoogleServiceAccountKey,
			Logf:              d.logf,
		})
	}
}

// openStateStore builds the state store (STATE-STORE.md):
// documents under <LogDir>/state/<user>/layout.json unless
// BOWNSER_STATE_DIR overrides. lazy on disk — nothing is
// created until the first accepted write.
func (d *Daemon) openStateStore(cfg config.Config) *statestore.Store {
	store := statestore.New(cfg.StateStoreDir(), cfg.DefaultAccountName())
	store.Logf = d.logf
	return store
}
