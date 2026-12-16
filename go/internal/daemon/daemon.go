// package daemon wires the pipeline: supervisor + irc client +
// channel state + burst + ingest + outbox + archive + shutdown,
// ported from bouncer/daemon.py. f6 lands the inbound half here;
// outbox/send (f7), archive (f9), and start/stop (f10) join it.
package daemon

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ozmos343/bownser/go/internal/aicommand"
	"github.com/ozmos343/bownser/go/internal/apiclient"
	"github.com/ozmos343/bownser/go/internal/apiserver"
	"github.com/ozmos343/bownser/go/internal/archive"
	"github.com/ozmos343/bownser/go/internal/burst"
	"github.com/ozmos343/bownser/go/internal/channelstate"
	"github.com/ozmos343/bownser/go/internal/config"
	"github.com/ozmos343/bownser/go/internal/irc"
	"github.com/ozmos343/bownser/go/internal/outboxstore"
	"github.com/ozmos343/bownser/go/internal/sendqueue"
	"github.com/ozmos343/bownser/go/internal/sentledger"
)

// API is the hardchats api surface the daemon uses. the real
// implementation is apiclient.Client; tests inject fakes. ingest
// and outbox are separate instances (separate connections) so a
// slow ingest post never queues ahead of an outbox poll.
type API interface {
	Ingest(events []*irc.Event, users map[string][]channelstate.User, status *irc.Status) bool
	GetOutbox() ([]apiclient.OutboxItem, bool)
	Ack(ids []string) bool
}

type Options struct {
	Config    config.Config
	API       API // nil = real client from config
	OutboxAPI API // nil = real client from config
	Logf      func(format string, args ...any)

	// Intercept is an extra slash-command hook in the outbox
	// loop, called for privmsg/message kind items after the
	// built-in /np check and before the built-in /ai (f8);
	// returning true consumes the item: it is marked in-flight
	// and the hook owns acking it via the supplied ack func
	// (which also clears in-flight). nil = no extra hook; /ai
	// is handled by the daemon itself.
	Intercept func(mid, channel, text string, ack func()) bool

	// AI overrides the bidipoqo client for /ai (tests). nil =
	// real aicommand client from config.
	AI AIHandler
	// AIPostGap overrides the echo-to-answer pause (tests).
	// zero = aiPostGap (2s, python AI_POST_GAP_SEC).
	AIPostGap time.Duration

	// NowPlayingFetch overrides the /np endpoint fetch (tests).
	NowPlayingFetch func() (map[string]any, error)

	// Version is the build stamp (main's -ldflags versionString)
	// surfaced in /status + /health; empty in tests/dev.
	Version string
}

type Daemon struct {
	cfg config.Config
	// f27: sessionUser/serverName identify this (user, server)
	// session; empty = primary user on cfg.IRCServer. root is
	// the primary daemon owning shared api/outbox/ledger;
	// nil = self. children are additional sessions.
	sessionUser string
	serverName  string
	// enabledFlag (f29): kill-switch state, flipped at runtime
	// by oz; atomic because api/status/supervisor read it
	// concurrently with the flip.
	enabledFlag atomic.Bool
	isChild     bool
	// child lifecycle (f29): per-child supervisor context +
	// cancel, guarded by lifeMu. nil cancel = not running.
	lifeMu      sync.Mutex
	childCancel context.CancelFunc
	root        *Daemon
	children    []*Daemon
	ledger      *sentledger.Ledger
	api         API
	outbox      API
	logf        func(format string, args ...any)
	opts        Options

	apiServer *apiserver.Server
	// f22 persistent outbox journal; nil = disabled/unavailable
	// (f21 in-memory behavior, logged at startup)
	outboxStore *outboxstore.Store
	client      *irc.Client
	state       *channelstate.State
	burst       *burst.Manager
	sendQueue   *sendqueue.Queue
	ndjson      *archive.NdjsonLogger
	drive       *archive.DriveArchiver

	// ingest buffer: bounded, drop-oldest, as python's deque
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

	// f24 recent ring + ui conversation list; f32 whois/away waits
	recentMu   sync.Mutex
	recent     map[string][]*irc.Event
	uiMu       sync.Mutex
	uiConvs    map[string]bool
	cmdMu      sync.Mutex
	whoisWaits map[string]whoisWait
	awayWait   whoisWait

	runningMu sync.Mutex
	running   bool
	cancel    context.CancelFunc
	runCtx    context.Context // root ctx while running (f29 child starts)
	wg        sync.WaitGroup

	// /ai tasks (submit + poll/post, one set per command):
	// tracked so shutdown cancels them, python's _ai_tasks
	ai        AIHandler
	aiCtx     context.Context
	aiCancel  context.CancelFunc
	aiMu      sync.Mutex
	aiStopped bool
	aiWG      sync.WaitGroup
}

// primaryUser is the legacy-config user (f27 user one).
func (d *Daemon) primaryUser() string {
	if d.cfg.PrimaryUser != "" {
		return d.cfg.PrimaryUser
	}
	return "oz"
}

// userName is this daemon session's user. the primary daemon is
// the primary user; f27 child sessions override via sessionUser.
func (d *Daemon) userName() string {
	if d.sessionUser != "" {
		return d.sessionUser
	}
	return d.primaryUser()
}

func New(opts Options) *Daemon {
	cfg := opts.Config
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	d := &Daemon{
		cfg:       cfg,
		logf:      logf,
		opts:      opts,
		state:     channelstate.New(cfg.IRCNick),
		bufferCap: cfg.MaxIngestBufferSize,
		lastAct:   time.Now(),
		inFlight:  map[string]bool{},
	}
	d.enabledFlag.Store(true) // primary always enabled
	if d.bufferCap <= 0 {
		// python deque(maxlen=0) drops everything; a zero/negative
		// config value is an operator error, not a mode. keep the
		// python default rather than silently eating all ingest.
		d.bufferCap = 5000
	}
	d.api = opts.API
	if d.api == nil {
		d.api = apiclient.New(cfg.BouncerAPIBase, cfg.BouncerAPIToken,
			apiclient.Options{Logf: logf})
	}
	d.outbox = opts.OutboxAPI
	if d.outbox == nil {
		d.outbox = apiclient.New(cfg.BouncerAPIBase, cfg.BouncerAPIToken,
			apiclient.Options{Logf: logf})
	}
	d.client = irc.NewClient(irc.ClientConfig{
		Server:   cfg.IRCServer,
		Port:     cfg.IRCPort,
		TLS:      cfg.IRCTLS,
		Nick:     cfg.IRCNick,
		User:     cfg.IRCUser,
		Realname: cfg.IRCRealname,
		Channels: cfg.IRCChannels,
		SASLUser: cfg.IRCSASLUser,
		SASLPass: cfg.IRCSASLPass,
		OnEvent:  d.HandleEvent,
		Logf:     logf,
	})
	d.connectedFn = d.client.IsConnected
	d.ai = opts.AI
	if d.ai == nil {
		d.ai = aicommand.New(cfg.BidipoqoAPIBase,
			cfg.BidipoqoSubmitToken, logf)
	}
	d.aiCtx, d.aiCancel = context.WithCancel(context.Background())
	d.burst = d.newBurst()
	d.initSendQueue()
	d.initArchive()
	d.openOutboxStore()
	d.openLedger()
	d.loadUIConversations()
	// f20/f21 api server exists from construction so publish
	// points never nil-check transport state; listener itself
	// starts only when configured (startAPI).
	d.apiServer = apiserver.New(apiserver.Options{
		PasscodeHash:    cfg.APIPasscodeHash,
		Secret:          cfg.APISessionSecret,
		MachineToken:    cfg.APIMachineToken,
		TrustProxy:      cfg.APITrustProxy,
		State:           d,
		OnCommand:       d.handlePubsubCommand,
		OnUserState:     d.SetUserEnabled,
		InitialMarkRead: d.initialMarkRead(),
		OnMarkRead:      d.handleMarkRead,
		// f23: nil when ARCHIVE_TOKEN unset (503, labeled);
		// f27 wrapper scopes by conversation owner.
		Archive: daemonArchive{root: d, client: apiserver.NewArchiveClient(
			cfg.ArchiveBase, cfg.ArchiveToken, d.archiveResolve)},
		// f27 auth scoping + f33 ledger query
		UserTokens:    d.userTokens(),
		PrimaryUser:   d.primaryUser(),
		PrimaryServer: cfg.IRCServer,
		KnownUsers:    d.knownUsersPreChildren(),
		Ledger:        d.ledger,
		Logf:          logf,
	})
	d.buildChildren()
	// children exist now: refresh publish fan-out user list
	d.apiServer.SetKnownUsers(d.knownUsers())
	return d
}

// knownUsersPreChildren: users from config before sessions are
// built (api server construction order).
func (d *Daemon) knownUsersPreChildren() []string {
	out := []string{d.primaryUser()}
	for _, u := range d.cfg.Users {
		found := false
		for _, existing := range out {
			if existing == u.Name {
				found = true
			}
		}
		if !found {
			out = append(out, u.Name)
		}
	}
	return out
}

// archiveResolve maps a primary conversation id (final or
// alias) to the archive service channel key.
func (d *Daemon) archiveResolve(conversation string) (string, error) {
	sess, channel, err := d.resolveConversation(conversation)
	if err != nil {
		return "", err
	}
	if sess.isChild {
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
	if d.isChild {
		return // f27: child traffic never enters oz's kv namespace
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
	d.api.Ingest(nil, nil, &irc.Status{
		Nick:   d.client.Nick(),
		Server: d.cfg.IRCServer,
	})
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
	if d.cfg.ArchiveToDrive {
		d.drive = archive.NewDriveArchiver(archive.DriveOptions{
			LogDir:            d.cfg.LogDir,
			FlushInterval:     time.Duration(d.cfg.ArchiveFlushIntervalSec) * time.Second,
			FolderID:          d.cfg.DriveFolderID,
			ServiceAccountKey: d.cfg.GoogleServiceAccountKey,
			Logf:              d.logf,
		})
	}
}
