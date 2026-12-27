// package apiserver is f20 (phase 1.5): bownser's own http api +
// auth. decisions, labeled:
//
//   - auth model: passcode -> hmac session token, wire-compatible
//     with hardchats _lib.js ({v:1,exp} base64url payload, hmac-
//     sha256 sig, bouncer_session cookie) so one secret family
//     (BOUNCER_UI_SECRET / BOUNCER_UI_PASSCODE_HASH) serves both.
//     signed-request (per-request hmac) evaluated and rejected for
//     browser/tui clients: the signing secret would live in client
//     code, which is a bearer token with extra steps. machine
//     clients use a static bearer (BOWNSER_API_TOKEN), revocable
//     independently of oz's session.
//   - no unauthenticated surface: /health is authed too (spec).
//     unknown paths 401 before 404 so route existence isn't an
//     oracle for bogus traffic.
//   - fail closed: no passcode hash + no secret + no machine
//     token = nothing authenticates, /auth issues nothing.
//   - rate limiting: fixed-window per client ip, stricter on
//     /auth. x-forwarded-for honored only with TrustProxy (the
//     caddy proxy hop); default off so direct listeners can't be
//     spoofed into fresh buckets. limiter is api-local; it can
//     never stall irc/ingest paths.
//   - conversation ids namespaced from day one:
//     irc:<server>:<channel>, messenger:<id>, etc (f25/f26-ready).
//
// f21 pubsub, f22 persistent queue, f23 granular endpoints shape
// onto this server later; f20 proves auth + routing + minimal
// status/conversations.
package apiserver

import (
	"context"
	"strconv"

	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/casuconsulto/bownser/go/internal/complete"
	"github.com/casuconsulto/bownser/go/internal/sentledger"
	"github.com/casuconsulto/bownser/go/internal/statestore"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Status struct {
	Nick      string `json:"nick"`
	Server    string `json:"server"`
	Connected bool   `json:"connected"`
	Version   string `json:"version,omitempty"`
	// f27: acting user + per-(user,server) connection states.
	// top-level nick/server/connected stay the acting account's first session
	// (hardchats ui + pre-f27 clients read those).
	User    string         `json:"user,omitempty"`
	Servers []ServerStatus `json:"servers,omitempty"`
}

// ServerStatus is one (user, server) supervisor's state (f27).
type ServerStatus struct {
	User      string `json:"user"`
	Server    string `json:"server"`
	Nick      string `json:"nick"`
	Connected bool   `json:"connected"`
	Enabled   bool   `json:"enabled"`
}

type Conversation struct {
	ID       string `json:"id"`
	Protocol string `json:"protocol"`
	User     string `json:"user,omitempty"` // f27 owner
	Server   string `json:"server,omitempty"`
	Channel  string `json:"channel"`
	Users    int    `json:"users"`
	DM       bool   `json:"dm,omitempty"`
	Topic    string `json:"topic,omitempty"` // f23
	// UI: conversation is on the ui list (explicit join / open
	// dm), as opposed to merely joined by the daemon (f24;
	// dec 7 ruling: the ui list is oz's, not the daemon's set).
	UI bool `json:"ui,omitempty"`
}

// State is what the daemon exposes; f23 grows this surface.
type State interface {
	Status() Status
	Conversations() []Conversation
}

// UserState is the f27 optional extension: per-user status +
// conversation lists. without it, legacy State data is treated
// as the default account's (other users see empty).
type UserState interface {
	StatusFor(user string) Status
	ConversationsFor(user string) []Conversation
}

// SentLedger is the f33 query surface (sentledger.Ledger).
type SentLedger interface {
	Query(user, channel, text string, since, until float64) (sentledger.Record, bool, error)
}

// DefaultSessionTTL is the passcode/passkey session lifetime:
// 30 days, sliding (see Options.SessionTTL). must match
// hardchats SESSION_TTL_MS — the two minters share one token shape.
const DefaultSessionTTL = 30 * 24 * time.Hour

type Options struct {
	// PasscodeHash is sha256 hex of the ui passcode
	// (BOUNCER_UI_PASSCODE_HASH). Secret is the hmac session
	// secret (BOUNCER_UI_SECRET; falls back to PasscodeHash,
	// mirroring hardchats sessionSecret()).
	PasscodeHash string
	Secret       string
	// MachineToken is an optional static bearer for non-browser
	// clients (BOWNSER_API_TOKEN).
	MachineToken string
	// MCPToken is the dedicated casu-mcp bouncer bearer
	// (BOWNSER_MCP_TOKEN): acts as MCPUser, so
	// bouncer_* tools read/send as that account, but revoking it touches
	// neither the passcode session nor machine/per-user tokens.
	MCPToken string
	State    State
	// SessionTTL zero = DefaultSessionTTL (30d, hardchats
	// SESSION_TTL_MS). sessions slide: an authed request with
	// under half the ttl left gets a fresh full-ttl session
	// (cookie + X-Session-Token header), so daily use never
	// re-asks the passcode; only 30d idle expires (oz dec 27:
	// re-entering every day was the bug).
	SessionTTL time.Duration
	// TrustProxy honors x-forwarded-for for rate-limit identity.
	// Only behind the caddy proxy hop; default off.
	TrustProxy bool
	// Rate limits per minute per ip; zero = defaults
	// (auth 10, general 240).
	AuthLimitPerMinute    int
	GeneralLimitPerMinute int
	// f21 pubsub: OnCommand receives client-published
	// message/control (daemon routes via send queue). nil =
	// subscribe-only, publishes get an error envelope.
	OnCommand func(Command) error
	// f22 mark-read persistence: InitialMarkRead seeds hello
	// markers from the journal; OnMarkRead journals before
	// broadcast (error = refuse, no broadcast). nil OnMarkRead
	// = f21 in-memory only.
	// f27: markers are per-user; OnMarkRead returns the
	// canonical (final-shape) conversation id it journaled.
	InitialMarkRead map[string]map[string]string
	OnMarkRead      func(user, conversation, eventID string) (string, error)
	// auth scoping: per-account static bearer tokens (users
	// file), admin role list, default account for legacy-id
	// aliasing, mcp-token account, known account list.
	UserTokens    map[string]string
	AdminUsers    []string
	DefaultUser   string
	DefaultServer string
	MCPUser       string
	KnownUsers    []string
	// f33 sent-ledger query backend; nil = 503.
	Ledger SentLedger
	// f34 typing autocomplete; nil = /complete answers empty.
	Complete *complete.Service
	// state store (STATE-STORE.md): per-user typed documents,
	// layout first; nil = /state/* 503, hello omits state.
	StateStore *statestore.Store
	// StateWriteLimitPerMinute per user (zero = 60).
	StateWriteLimitPerMinute int
	// ReplaySize bounds the resume ring (zero = 1000).
	ReplaySize int
	// ConnBuffer bounds per-connection outbound queue; full =
	// slow consumer dropped to resync (zero = 128).
	ConnBuffer int
	// PublishLimitPerMinute per ws connection (zero = 120).
	PublishLimitPerMinute int
	// f23 history/search backend; nil = 503 archive unavailable.
	Archive Archive
	// kill switch: OnUserState flips an account
	// enabled/disabled (admin/machine only, enforced here and
	// in the daemon). nil = 503.
	OnUserState func(actor, user string, enabled bool) error
	// f29 per-user flood caps (api + ws publishes); zero =
	// defaults (send 60/min, control 20/min).
	SendLimitPerMinute    int
	ControlLimitPerMinute int
	// SessionUser is the user a passcode-session token acts as
	// (f32 per-user control shape; f27 maps tokens to users).
	// zero = "oz". machine bearer acts as "machine".
	SessionUser string
	// passkey login (passkey.go): PasskeyFile is the credential
	// registry path (beside the users file); empty = passkey
	// endpoints 503, passcode unaffected. PasskeyRPID defaults
	// to the apex casuconsulto.click (oz dec 20 2026; see
	// webauthn.go), PasskeyOrigin to the hardchats page hosts;
	// overrides exist for dev only.
	PasskeyFile   string
	PasskeyRPID   string
	PasskeyOrigin string
	Logf          func(format string, args ...any)
	Now           func() time.Time // tests
}

type Server struct {
	opts      Options
	secret    string
	passkeys  *passkeyStore // nil = passkey login not configured
	limiter   *limiter
	http      *http.Server
	mu        sync.Mutex // hub (pubsub.go)
	hub       *hub
	startedAt time.Time
}

func New(opts Options) *Server {
	if opts.SessionTTL == 0 {
		opts.SessionTTL = DefaultSessionTTL
	}
	if opts.AuthLimitPerMinute == 0 {
		opts.AuthLimitPerMinute = 10
	}
	if opts.GeneralLimitPerMinute == 0 {
		opts.GeneralLimitPerMinute = 240
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	secret := opts.Secret
	if secret == "" {
		secret = opts.PasscodeHash
	}
	srv := &Server{opts: opts, secret: secret, limiter: newLimiter(opts.Now), startedAt: opts.Now()}
	if opts.PasskeyFile != "" {
		srv.passkeys = newPasskeyStore(opts.PasskeyFile, opts.Now, opts.Logf)
	}
	return srv
}

// SetKnownUsers refreshes the publish fan-out user list (f27:
// daemon builds child sessions after the api server exists).
func (s *Server) SetKnownUsers(users []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.KnownUsers = users
}

// Configured reports whether any auth material exists. The
// daemon refuses to start the listener when false (fail closed,
// daemon itself continues).
func (s *Server) Configured() bool {
	return s.secret != "" || s.opts.MachineToken != "" ||
		s.opts.MCPToken != ""
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth", s.handleAuth)
	// passkey alternative (passkey.go): options + assertion are
	// unauthenticated by design (they ARE the login); enroll is
	// gated inside the handlers by session/passcode.
	mux.HandleFunc("POST /auth/passkey/options", s.handlePasskeyOptions)
	mux.HandleFunc("POST /auth/passkey", s.handlePasskeyLogin)
	mux.HandleFunc("POST /auth/passkey/enroll/options", s.handlePasskeyEnrollOptions)
	mux.HandleFunc("POST /auth/passkey/enroll", s.handlePasskeyEnroll)
	mux.HandleFunc("GET /auth/passkey/status", s.handlePasskeyStatus)
	mux.HandleFunc("GET /health", s.authed(s.handleHealth))
	mux.HandleFunc("GET /status", s.authed(s.handleStatus))
	mux.HandleFunc("GET /conversations", s.authed(s.handleConversations))
	mux.HandleFunc("GET /channels", s.authed(s.handleChannels))
	mux.HandleFunc("GET /users", s.authed(s.handleUsers))
	mux.HandleFunc("GET /history", s.authed(s.handleHistory))
	mux.HandleFunc("GET /search", s.authed(s.handleSearch))
	mux.HandleFunc("POST /search", s.authed(s.handleSearch))
	mux.HandleFunc("GET /recent", s.authed(s.handleRecent))
	mux.HandleFunc("POST /send", s.authed(s.handleSend))
	mux.HandleFunc("POST /join", s.authed(s.handleJoinPart("join")))
	mux.HandleFunc("POST /part", s.authed(s.handleJoinPart("part")))
	mux.HandleFunc("POST /user-state", s.authed(s.handleUserState))
	mux.HandleFunc("GET /sent-ledger", s.authed(s.handleSentLedger))
	mux.HandleFunc("POST /complete", s.authed(s.handleComplete))
	mux.HandleFunc("GET /state/layout", s.authed(s.handleGetLayout))
	mux.HandleFunc("PUT /state/layout", s.authed(s.handlePutLayout))
	mux.HandleFunc("GET /complete/prefs", s.authed(s.handleCompletePrefs))
	mux.HandleFunc("POST /complete/prefs", s.authed(s.handleCompletePrefs))
	mux.HandleFunc("GET /ws", s.authed(s.handleWS))
	// everything else: auth first, then 404 (no route oracle).
	mux.HandleFunc("/", s.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, map[string]any{"ok": false, "error": "not found"})
	}))
	return s.cors(s.rateLimit(mux))
}

// cors (f24): the hardchats ui lives on hardchats.* while the api
// lives on api.*; bearer auth (no cookies cross-origin) + an
// origin allowlist of casuconsulto.click and its subdomains.
// preflight carries no auth material by design and is answered
// before auth; every actual request still authenticates. no
// allow-credentials: the session cookie stays same-origin.
func corsOriginAllowed(origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	host := u.Hostname()
	return host == "casuconsulto.click" ||
		strings.HasSuffix(host, ".casuconsulto.click")
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if corsOriginAllowed(origin) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Expose-Headers", "X-Session-Token, X-Session-Exp")
			h.Add("Vary", "Origin")
			if r.Method == http.MethodOptions &&
				r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				h.Set("Access-Control-Max-Age", "86400")
				w.WriteHeader(204)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// ListenAndServe blocks; ctx cancel shuts down gracefully.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	s.http = &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- s.http.ListenAndServe() }()
	select {
	case err := <-errCh:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	case <-ctx.Done():
		s.closeAllConns()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.http.Shutdown(shutCtx)
		return nil
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func unauthorized(w http.ResponseWriter) {
	writeJSON(w, 401, map[string]any{"ok": false, "error": "unauthorized"})
}

// --- auth -------------------------------------------------------

func (s *Server) passcodeMatches(passcode string) bool {
	if passcode == "" || s.opts.PasscodeHash == "" {
		return false
	}
	sum := sha256.Sum256([]byte(passcode))
	digest := hex.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(digest),
		[]byte(strings.ToLower(s.opts.PasscodeHash))) == 1
}

func (s *Server) signSession(exp time.Time) string {
	return s.signSessionFor(s.sessionUser(), exp)
}

// signSessionFor: the token carries its user (f27). pre-f27
// tokens (hardchats-minted {v:1,exp}, no user claim) verify as
// the session user (oz) — no forced re-login at cutover.
func (s *Server) signSessionFor(user string, exp time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString(
		[]byte(`{"v":1,"exp":` + itoa(exp.UnixMilli()) +
			`,"user":` + strconv.Quote(user) + `}`))
	mac := hmac.New(sha256.New, []byte(s.secret))
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// verifySession returns the token's user ("" = invalid).
func (s *Server) verifySession(token string) string {
	user, _ := s.verifySessionExp(token)
	return user
}

// verifySessionExp also returns the token expiry (unix ms) so
// the sliding renewal can tell a session due for refresh.
func (s *Server) verifySessionExp(token string) (string, int64) {
	if token == "" || s.secret == "" {
		return "", 0
	}
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sig == "" {
		return "", 0
	}
	mac := hmac.New(sha256.New, []byte(s.secret))
	mac.Write([]byte(payload))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return "", 0
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return "", 0
	}
	var data struct {
		V    int    `json:"v"`
		Exp  int64  `json:"exp"`
		User string `json:"user"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return "", 0
	}
	if data.V != 1 || data.Exp <= s.opts.Now().UnixMilli() {
		return "", 0
	}
	if data.User == "" {
		return s.sessionUser(), data.Exp // pre-f27 token: oz
	}
	return data.User, data.Exp
}

// wsBearerProtocol is the subprotocol name a browser client
// offers alongside its session token: browsers cannot set an
// Authorization header on a websocket, and a token in the url
// would land in proxy logs. the server selects only this name
// back, never the token.
const wsBearerProtocol = "bownser.bearer"

func (s *Server) sessionUser() string {
	if s.opts.SessionUser != "" {
		return s.opts.SessionUser
	}
	return "oz"
}

// authKind is how a request authenticated. most endpoints
// only care about the acting user; state writes additionally
// refuse machine/mcp kinds (operator tooling is not a ui).
type authKind int

const (
	authNone      authKind = iota
	authSession            // passcode session (cookie/bearer/ws subprotocol)
	authUserToken          // per-account static bearer (users file)
	authMachine            // BOWNSER_API_TOKEN
	authMCP                // BOWNSER_MCP_TOKEN, acts as MCPUser
)

// authedUser resolves the acting user for a request (f32):
// passcode session (cookie, bearer, or ws subprotocol token) =
// SessionUser; machine bearer = "machine". "" = unauthenticated.
func (s *Server) authedUser(r *http.Request) string {
	user, _ := s.authedIdentity(r)
	return user
}

func (s *Server) authedIdentity(r *http.Request) (string, authKind) {
	user, kind, _ := s.authedIdentityExp(r)
	return user, kind
}

// authedIdentityExp also returns the session expiry (unix ms,
// 0 for non-session auth) for sliding renewal.
func (s *Server) authedIdentityExp(r *http.Request) (string, authKind, int64) {
	if c, err := r.Cookie("bouncer_session"); err == nil {
		if user, exp := s.verifySessionExp(c.Value); user != "" {
			return user, authSession, exp
		}
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		presented := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if user, exp := s.verifySessionExp(presented); user != "" {
			return user, authSession, exp
		}
		// f27 per-user static tokens (users file api_token)
		for user, token := range s.opts.UserTokens {
			if token != "" &&
				subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1 {
				return user, authUserToken, 0
			}
		}
		if s.opts.MachineToken != "" &&
			subtle.ConstantTimeCompare([]byte(presented), []byte(s.opts.MachineToken)) == 1 {
			return "machine", authMachine, 0
		}
		// dedicated casu-mcp bouncer token acts as MCPUser
		if s.opts.MCPToken != "" &&
			subtle.ConstantTimeCompare([]byte(presented), []byte(s.opts.MCPToken)) == 1 {
			return s.mcpUser(), authMCP, 0
		}
		return "", authNone, 0
	}
	// websocket subprotocol: "bownser.bearer, <session token>"
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		parts := strings.Split(v, ",")
		for i, p := range parts {
			if strings.TrimSpace(p) == wsBearerProtocol && i+1 < len(parts) {
				if user, exp := s.verifySessionExp(strings.TrimSpace(parts[i+1])); user != "" {
					return user, authSession, exp
				}
			}
		}
	}
	return "", authNone, 0
}

// defaultUser: account legacy ids and defaults resolve to.
func (s *Server) defaultUser() string {
	if s.opts.DefaultUser != "" {
		return s.opts.DefaultUser
	}
	return s.sessionUser()
}

// isAdmin: admin is an api authorization role on an account.
func (s *Server) isAdmin(user string) bool {
	for _, u := range s.opts.AdminUsers {
		if u == user {
			return true
		}
	}
	return false
}

// mcpUser: account the dedicated mcp token acts as.
func (s *Server) mcpUser() string {
	if s.opts.MCPUser != "" {
		return s.opts.MCPUser
	}
	return s.sessionUser()
}

// ownerOfConversation resolves a conversation id's user.
// final shape irc:<user>:<server>:<channel>; pre-f27 alias
// irc:<server>:<channel> is the default account's. a known user
// name in segment two decides; otherwise a dotted segment is a
// server hostname (legacy), a bare segment is a user.
func (s *Server) ownerOfConversation(id string) string {
	parts := strings.SplitN(id, ":", 4)
	if len(parts) < 3 || parts[0] != "irc" {
		return ""
	}
	for _, u := range s.opts.KnownUsers {
		if parts[1] == u {
			return u
		}
	}
	if len(parts) == 4 && !strings.Contains(parts[1], ".") {
		return parts[1]
	}
	return s.defaultUser()
}

// canonicalConversation rewrites a legacy alias id to final
// shape for the default account; final ids pass through.
func (s *Server) canonicalConversation(id string) string {
	parts := strings.SplitN(id, ":", 4)
	if len(parts) == 3 && parts[0] == "irc" &&
		s.ownerOfConversation(id) == s.defaultUser() {
		return "irc:" + s.defaultUser() + ":" + parts[1] + ":" + parts[2]
	}
	return id
}

// authorizeConversation (writes): machine any; a user only
// their own. oz sending/marking-read as tacitus stays 403
// (f27 contract, f31 keeps it).
func (s *Server) authorizeConversation(user, id string) bool {
	if user == "machine" {
		return true
	}
	owner := s.ownerOfConversation(id)
	if owner == "" {
		return true // malformed id: downstream 400/404, nothing to leak
	}
	return owner == user
}

// authorizeReadConversation: writes' rule plus admin accounts
// may read any account's conversations, read-only. no other
// cross-account read exists.
func (s *Server) authorizeReadConversation(user, id string) bool {
	if s.isAdmin(user) {
		return true
	}
	return s.authorizeConversation(user, id)
}

// viewUser resolves ?user= for read endpoints: absent =
// acting user; admin/machine may view a known other user;
// anyone else viewing another user is 403, unknown user 404.
// ok=false means the error response is already written.
func (s *Server) viewUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	acting := s.authedUser(r)
	target := r.URL.Query().Get("user")
	if target == "" || target == acting {
		return acting, true
	}
	if acting != "machine" && !s.isAdmin(acting) {
		forbidden(w)
		return "", false
	}
	for _, u := range s.knownUsers() {
		if u == target {
			return target, true
		}
	}
	writeJSON(w, 404, map[string]any{"ok": false, "error": "unknown user"})
	return "", false
}

func forbidden(w http.ResponseWriter) {
	writeJSON(w, 403, map[string]any{"ok": false, "error": "forbidden"})
}

// statusFor/conversationsFor: UserState when the daemon offers
// it; legacy State belongs to the default account.
func (s *Server) statusFor(user string) Status {
	if s.opts.State == nil {
		return Status{}
	}
	if us, ok := s.opts.State.(UserState); ok {
		return us.StatusFor(user)
	}
	if user != s.defaultUser() && user != "machine" && !s.isAdmin(user) {
		return Status{User: user}
	}
	st := s.opts.State.Status()
	st.User = user
	return st
}

func (s *Server) conversationsFor(user string) []Conversation {
	if s.opts.State == nil {
		return []Conversation{}
	}
	if us, ok := s.opts.State.(UserState); ok {
		convs := us.ConversationsFor(user)
		if convs == nil {
			return []Conversation{}
		}
		return convs
	}
	if user != s.defaultUser() && user != "machine" && !s.isAdmin(user) {
		return []Conversation{}
	}
	convs := s.opts.State.Conversations()
	if convs == nil {
		return []Conversation{}
	}
	return convs
}

func (s *Server) authedRequest(r *http.Request) bool {
	return s.authedUser(r) != ""
}

func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, kind, exp := s.authedIdentityExp(r)
		if user == "" {
			unauthorized(w)
			return
		}
		s.renewSession(w, r, user, kind, exp)
		next(w, r)
	}
}

// renewSession slides a passcode/passkey session: under half
// the ttl left, mint a fresh full-ttl token and hand it back
// as cookie (browser) and X-Session-Token/-Exp headers (bearer
// clients like la.irc persist it over their stored token).
// a legacy 24h token renews on its first authed request after
// deploy, so nobody re-enters the passcode for the upgrade.
// non-session auth (machine/mcp/user tokens) never renews.
func (s *Server) renewSession(w http.ResponseWriter, r *http.Request, user string, kind authKind, expMillis int64) {
	if kind != authSession || expMillis == 0 {
		return
	}
	now := s.opts.Now()
	if expMillis-now.UnixMilli() >= s.opts.SessionTTL.Milliseconds()/2 {
		return
	}
	exp := now.Add(s.opts.SessionTTL)
	token := s.signSessionFor(user, exp)
	w.Header().Set("Set-Cookie", s.sessionCookie(token, r))
	w.Header().Set("X-Session-Token", token)
	w.Header().Set("X-Session-Exp", itoa(exp.UnixMilli()))
}

func (s *Server) sessionCookie(token string, r *http.Request) string {
	secure := ""
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		secure = "; Secure"
	}
	return "bouncer_session=" + token +
		"; HttpOnly; SameSite=Strict; Path=/; Max-Age=" +
		itoa(int64(s.opts.SessionTTL.Seconds())) + secure
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	if s.opts.PasscodeHash == "" || s.secret == "" {
		writeJSON(w, 503, map[string]any{"ok": false, "error": "auth not configured"})
		return
	}
	var body struct {
		Passcode string `json:"passcode"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if dec.Decode(&body) != nil || !s.passcodeMatches(body.Passcode) {
		unauthorized(w)
		return
	}
	s.issueSession(w, r, s.sessionUser())
}

// issueSession mints the session response shared by passcode and
// passkey login: same token shape, same cookie, same body. the
// two login paths differ only in how the user proved themselves.
func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, user string) {
	exp := s.opts.Now().Add(s.opts.SessionTTL)
	token := s.signSessionFor(user, exp)
	w.Header().Set("Set-Cookie", s.sessionCookie(token, r))
	writeJSON(w, 200, map[string]any{
		"ok": true, "token": token, "exp": exp.UnixMilli(),
	})
}

// --- endpoints --------------------------------------------------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	st := Status{}
	if s.opts.State != nil {
		st = s.opts.State.Status()
	}
	arch := map[string]any{"configured": false}
	if s.opts.Archive != nil {
		arch = map[string]any{"configured": true, "ok": false}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if health, err := s.opts.Archive.Health(ctx); err == nil {
			arch = map[string]any{"configured": true, "ok": true}
			for k, v := range health {
				if k != "ok" {
					arch[k] = v
				}
			}
		} else if s.opts.Logf != nil {
			s.opts.Logf("api: archive health failed: %v", err)
		}
	}
	// daemon health is 200 even when archive is down: archive
	// state is reported, not conflated (f24 granular states).
	writeJSON(w, 200, map[string]any{
		"ok": true, "connected": st.Connected,
		"version": st.Version, "archive": arch,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	user := s.authedUser(r)
	view, ok := s.viewUser(w, r)
	if !ok {
		return
	}
	st := s.statusFor(view)
	convs := len(s.conversationsFor(view))
	writeJSON(w, 200, map[string]any{
		"ok": true, "nick": st.Nick, "server": st.Server,
		"connected": st.Connected, "version": st.Version,
		"user": user, "view_user": view, "servers": st.Servers,
		"conversations":      convs,
		"uptime_sec":         int64(s.opts.Now().Sub(s.startedAt).Seconds()),
		"archive_configured": s.opts.Archive != nil,
	})
}

func (s *Server) handleConversations(w http.ResponseWriter, r *http.Request) {
	view, ok := s.viewUser(w, r)
	if !ok {
		return
	}
	convs := s.conversationsFor(view)
	writeJSON(w, 200, map[string]any{
		"ok": true, "conversations": convs, "view_user": view})
}

// handleSend is the f27/f33 api send path: same OnCommand seam
// as ws publishes (journal, pacing, ledger at ack), source=api.
// auth-scoped: a user sends only as themselves.
func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	user := s.authedUser(r)
	var body struct {
		Conversation string `json:"conversation"`
		Text         string `json:"text"`
		Kind         string `json:"kind"`
		ClientID     string `json:"client_id"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	if dec.Decode(&body) != nil || body.Conversation == "" || body.Text == "" {
		writeJSON(w, 400, map[string]any{"ok": false,
			"error": "conversation + text required"})
		return
	}
	if !s.authorizeConversation(user, body.Conversation) {
		forbidden(w)
		return
	}
	if ok, retry := s.allowUserPublish(user, false); !ok {
		rateLimited(w, retry)
		return
	}
	if s.opts.OnCommand == nil {
		writeJSON(w, 503, map[string]any{"ok": false, "error": "publishing not wired"})
		return
	}
	clientID := body.ClientID
	if clientID == "" {
		clientID = "api-" + itoa(s.opts.Now().UnixNano())
	}
	err := s.opts.OnCommand(Command{
		Type: "message", ClientID: clientID,
		Conversation: body.Conversation, Text: body.Text,
		Kind: body.Kind, User: user, Source: "api",
	})
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "client_id": clientID})
}

// handleSentLedger is the f33 query endpoint: exact text +
// channel + optional time window -> match + record. admin
// queries any user read-only; other users only their own;
// machine any.
func (s *Server) handleSentLedger(w http.ResponseWriter, r *http.Request) {
	user := s.authedUser(r)
	q := r.URL.Query()
	target := q.Get("user")
	if target == "" {
		target = user
	}
	if user != "machine" && !s.isAdmin(user) && target != user {
		forbidden(w)
		return
	}
	channel, text := q.Get("channel"), q.Get("text")
	if channel == "" || text == "" {
		writeJSON(w, 400, map[string]any{"ok": false,
			"error": "channel + text required"})
		return
	}
	var since, until float64
	for _, kv := range []struct {
		name string
		dst  *float64
	}{{"since", &since}, {"until", &until}} {
		if raw := q.Get(kv.name); raw != "" {
			f, err := strconv.ParseFloat(raw, 64)
			if err != nil || f < 0 {
				writeJSON(w, 400, map[string]any{"ok": false,
					"error": "bad " + kv.name})
				return
			}
			*kv.dst = f
		}
	}
	if s.opts.Ledger == nil {
		writeJSON(w, 503, map[string]any{"ok": false, "error": "sent-ledger unavailable"})
		return
	}
	rec, found, err := s.opts.Ledger.Query(target, channel, text, since, until)
	if err != nil {
		if s.opts.Logf != nil {
			s.opts.Logf("api: sent-ledger query failed: %v", err)
		}
		writeJSON(w, 500, map[string]any{"ok": false,
			"error": "sent-ledger chain broken", "chain_ok": false})
		return
	}
	body := map[string]any{"ok": true, "match": found, "user": target,
		"channel": channel, "chain_ok": true}
	if found {
		body["record"] = rec
	}
	writeJSON(w, 200, body)
}

// --- rate limiting ----------------------------------------------

type bucket struct {
	windowStart time.Time
	count       int
}

type limiter struct {
	mu      sync.Mutex
	now     func() time.Time
	buckets map[string]*bucket
}

func newLimiter(now func() time.Time) *limiter {
	return &limiter{now: now, buckets: map[string]*bucket{}}
}

// allow reports whether key is under limit this minute window,
// and seconds until the window resets.
func (l *limiter) allow(key string, limit int) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// opportunistic cleanup so bogus-ip floods don't grow the map
	if len(l.buckets) > 4096 {
		for k, b := range l.buckets {
			if now.Sub(b.windowStart) >= time.Minute {
				delete(l.buckets, k)
			}
		}
	}
	b := l.buckets[key]
	if b == nil || now.Sub(b.windowStart) >= time.Minute {
		b = &bucket{windowStart: now}
		l.buckets[key] = b
	}
	retry := int(time.Until(b.windowStart.Add(time.Minute)).Seconds()) + 1
	if b.count >= limit {
		return false, retry
	}
	b.count++
	return true, retry
}

func (s *Server) clientIP(r *http.Request) string {
	if s.opts.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			return strings.TrimSpace(strings.Split(xff, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := s.clientIP(r)
		limit, key := s.opts.GeneralLimitPerMinute, "g:"+ip
		if r.URL.Path == "/auth" || strings.HasPrefix(r.URL.Path, "/auth/") {
			limit, key = s.opts.AuthLimitPerMinute, "a:"+ip
		}
		if r.URL.Path == "/complete" {
			limit, key = 900, "c:"+ip
		}
		if ok, retry := s.limiter.allow(key, limit); !ok {
			w.Header().Set("Retry-After", itoa(int64(retry)))
			writeJSON(w, 429, map[string]any{"ok": false, "error": "rate limited"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
