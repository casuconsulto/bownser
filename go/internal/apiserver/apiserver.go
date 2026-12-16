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
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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
}

type Conversation struct {
	ID       string `json:"id"`
	Protocol string `json:"protocol"`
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
	State        State
	// SessionTTL zero = 24h (hardchats SESSION_TTL).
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
	InitialMarkRead map[string]string
	OnMarkRead      func(conversation, eventID string) error
	// ReplaySize bounds the resume ring (zero = 1000).
	ReplaySize int
	// ConnBuffer bounds per-connection outbound queue; full =
	// slow consumer dropped to resync (zero = 128).
	ConnBuffer int
	// PublishLimitPerMinute per ws connection (zero = 120).
	PublishLimitPerMinute int
	// f23 history/search backend; nil = 503 archive unavailable.
	Archive Archive
	// SessionUser is the user a passcode-session token acts as
	// (f32 per-user control shape; f27 maps tokens to users).
	// zero = "oz". machine bearer acts as "machine".
	SessionUser string
	Logf        func(format string, args ...any)
	Now         func() time.Time // tests
}

type Server struct {
	opts      Options
	secret    string
	limiter   *limiter
	http      *http.Server
	mu        sync.Mutex // hub (pubsub.go)
	hub       *hub
	startedAt time.Time
}

func New(opts Options) *Server {
	if opts.SessionTTL == 0 {
		opts.SessionTTL = 24 * time.Hour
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
	return &Server{opts: opts, secret: secret, limiter: newLimiter(opts.Now), startedAt: opts.Now()}
}

// Configured reports whether any auth material exists. The
// daemon refuses to start the listener when false (fail closed,
// daemon itself continues).
func (s *Server) Configured() bool {
	return s.secret != "" || s.opts.MachineToken != ""
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth", s.handleAuth)
	mux.HandleFunc("GET /health", s.authed(s.handleHealth))
	mux.HandleFunc("GET /status", s.authed(s.handleStatus))
	mux.HandleFunc("GET /conversations", s.authed(s.handleConversations))
	mux.HandleFunc("GET /channels", s.authed(s.handleChannels))
	mux.HandleFunc("GET /users", s.authed(s.handleUsers))
	mux.HandleFunc("GET /history", s.authed(s.handleHistory))
	mux.HandleFunc("GET /search", s.authed(s.handleSearch))
	mux.HandleFunc("GET /recent", s.authed(s.handleRecent))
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
			h.Add("Vary", "Origin")
			if r.Method == http.MethodOptions &&
				r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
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
	payload := base64.RawURLEncoding.EncodeToString(
		[]byte(`{"v":1,"exp":` + itoa(exp.UnixMilli()) + `}`))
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

func (s *Server) verifySession(token string) bool {
	if token == "" || s.secret == "" {
		return false
	}
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sig == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(s.secret))
	mac.Write([]byte(payload))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	var data struct {
		V   int   `json:"v"`
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return false
	}
	return data.V == 1 && data.Exp > s.opts.Now().UnixMilli()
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

// authedUser resolves the acting user for a request (f32):
// passcode session (cookie, bearer, or ws subprotocol token) =
// SessionUser; machine bearer = "machine". "" = unauthenticated.
func (s *Server) authedUser(r *http.Request) string {
	if c, err := r.Cookie("bouncer_session"); err == nil && s.verifySession(c.Value) {
		return s.sessionUser()
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		presented := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if s.verifySession(presented) {
			return s.sessionUser()
		}
		if s.opts.MachineToken != "" &&
			subtle.ConstantTimeCompare([]byte(presented), []byte(s.opts.MachineToken)) == 1 {
			return "machine"
		}
		return ""
	}
	// websocket subprotocol: "bownser.bearer, <session token>"
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		parts := strings.Split(v, ",")
		for i, p := range parts {
			if strings.TrimSpace(p) == wsBearerProtocol && i+1 < len(parts) {
				if s.verifySession(strings.TrimSpace(parts[i+1])) {
					return s.sessionUser()
				}
			}
		}
	}
	return ""
}

func (s *Server) authedRequest(r *http.Request) bool {
	return s.authedUser(r) != ""
}

func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authedRequest(r) {
			unauthorized(w)
			return
		}
		next(w, r)
	}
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
	exp := s.opts.Now().Add(s.opts.SessionTTL)
	token := s.signSession(exp)
	secure := ""
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		secure = "; Secure"
	}
	w.Header().Set("Set-Cookie", "bouncer_session="+token+
		"; HttpOnly; SameSite=Strict; Path=/; Max-Age="+
		itoa(int64(s.opts.SessionTTL.Seconds()))+secure)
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
	st := Status{}
	convs := 0
	if s.opts.State != nil {
		st = s.opts.State.Status()
		convs = len(s.opts.State.Conversations())
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "nick": st.Nick, "server": st.Server,
		"connected": st.Connected, "version": st.Version,
		"conversations":      convs,
		"uptime_sec":         int64(s.opts.Now().Sub(s.startedAt).Seconds()),
		"archive_configured": s.opts.Archive != nil,
	})
}

func (s *Server) handleConversations(w http.ResponseWriter, r *http.Request) {
	convs := []Conversation{}
	if s.opts.State != nil {
		convs = s.opts.State.Conversations()
	}
	if convs == nil {
		convs = []Conversation{}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "conversations": convs})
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
		if r.URL.Path == "/auth" {
			limit, key = s.opts.AuthLimitPerMinute, "a:"+ip
		}
		if ok, retry := s.limiter.allow(key, limit); !ok {
			w.Header().Set("Retry-After", itoa(int64(retry)))
			writeJSON(w, 429, map[string]any{"ok": false, "error": "rate limited"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
