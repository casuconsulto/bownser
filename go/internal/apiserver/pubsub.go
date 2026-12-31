package apiserver

// f21 bidirectional pubsub. protocol (json text envelopes):
//
// server -> client:
//   hello      {seq, status, conversations, mark_read, state}
//   state      {seq, name, rev, doc, client}   state-store doc
//                                                write (layout)
//   event      {seq, conversation, event}        conversation event
//   users      {seq, conversation, users}        channel-scoped
//                                                snapshot on change
//   status     {seq, status}
//   mark_read  {seq, conversation, event_id}     other clients'
//   send_state {seq, client_id, state}           queued|sent
//   resync     {seq, reason}  resume gap; hello snapshot follows
//                                                state, live after
//   subscribed {conversations}                    filter ack
//   ack        {client_id, ok}                   publish accepted
//   error      {client_id?, error}
//   pong       {}
//
// client -> server:
//   subscribe  {conversations:[ids]}  filter; [] or ["*"] = all
//   message    {client_id, conversation, text, kind?}
//   control    {client_id, conversation, action, text}
//              action join|part|topic|mode|raw
//   mark_read  {conversation, event_id}
//   ping       {}
//
// resume: GET /ws?last_seq=N — replay ring envelopes with
// seq > N after hello; gap (N older than ring, or ahead of
// server) -> resync envelope, client refetches state (f23).
// seq is monotonic per daemon run; ring bounded (ReplaySize).
//
// slow consumers: per-conn buffered queue; publish never blocks
// (irc path calls Publish inline). full queue = drop conn with
// close 1013, client reconnects + resumes/resyncs.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Command is a client-published message/control, handed to the
// daemon (Options.OnCommand) which routes it through the send
// queue with f7 semantics. apiserver validates shape only.
type Command struct {
	Type         string // message | control
	ClientID     string
	Conversation string
	Text         string
	Kind         string // message kind: privmsg|action|notice
	Action       string // control action (f32 set; daemon validates)
	// User is the acting session user (f32): control execution
	// is user-scoped now so f27 multi-user is routing, not a
	// protocol change.
	User string
	// Source is the transport the publish arrived on: "ws"
	// (default) or "api" (POST /send). f33 ledger source.
	Source string
}

type envelope struct {
	Type          string            `json:"type"`
	Seq           uint64            `json:"seq"`
	Conversation  string            `json:"conversation,omitempty"`
	Event         json.RawMessage   `json:"event,omitempty"`
	Users         json.RawMessage   `json:"users,omitempty"`
	Status        *Status           `json:"status,omitempty"`
	Conversations []Conversation    `json:"conversations,omitempty"`
	MarkRead      map[string]string `json:"mark_read,omitempty"`
	ClientID      string            `json:"client_id,omitempty"`
	EventID       string            `json:"event_id,omitempty"`
	State         string            `json:"state,omitempty"`
	OK            *bool             `json:"ok,omitempty"`
	Error         string            `json:"error,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	Filter        []string          `json:"filter,omitempty"`
	User          string            `json:"user,omitempty"`
	// state store (STATE-STORE.md): name/rev/doc/client on
	// type=state; StateDocs carries {layout:{rev,doc}} on
	// hello/resync (wire name "state") so a reconnecting
	// client catches up without a separate fetch.
	Name      string          `json:"name,omitempty"`
	Rev       int64           `json:"rev,omitempty"`
	Doc       json.RawMessage `json:"doc,omitempty"`
	Client    string          `json:"client,omitempty"`
	StateDocs *stateSnapshot  `json:"-"` // wire "state", see MarshalJSON
	// target (f27): only this user's connections (plus machine)
	// receive the envelope. unexported: never on the wire.
	target string
}

// MarshalJSON resolves the wire-name collision: send_state
// envelopes carry state:"queued"|"sent" (pre-existing), hello/
// resync carry state:{layout:{rev,doc}} (STATE-STORE.md).
// duplicate json tags would make encoding/json drop both, so
// StateDocs is marshaled in here and wins when present (the
// two never coexist on one envelope).
func (e envelope) MarshalJSON() ([]byte, error) {
	type wire envelope
	data, err := json.Marshal(wire(e))
	if err != nil || e.StateDocs == nil {
		return data, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	state, err := json.Marshal(e.StateDocs)
	if err != nil {
		return nil, err
	}
	fields["state"] = state
	return json.Marshal(fields)
}

type hub struct {
	mu       sync.Mutex
	seq      uint64
	ring     []envelope
	ringCap  int
	conns    map[*wsClientConn]bool
	markRead map[string]map[string]string // user -> conv -> event id
}

type wsClientConn struct {
	ws     *wsConn
	send   chan []byte
	filter map[string]bool // nil = all
	done   chan struct{}
	once   sync.Once
	user   string   // acting session user (f32)
	scopes []string // nil = legacy deck/machine, unrestricted
}

func (c *wsClientConn) drop(code uint16, reason string) {
	c.once.Do(func() {
		close(c.done)
		c.ws.close(code, reason)
	})
}

func (s *Server) hubLocked() *hub {
	if s.hub == nil {
		cap := s.opts.ReplaySize
		if cap <= 0 {
			cap = 1000
		}
		mr := make(map[string]map[string]string, len(s.opts.InitialMarkRead))
		for user, markers := range s.opts.InitialMarkRead {
			cp := make(map[string]string, len(markers))
			for k, v := range markers {
				cp[s.canonicalConversation(k)] = v
			}
			mr[user] = cp
		}
		s.hub = &hub{ringCap: cap, conns: map[*wsClientConn]bool{},
			markRead: mr}
	}
	return s.hub
}

// publish assigns seq, rings, fans out non-blocking. slow
// consumers are dropped, never backpressured.
func (s *Server) publish(env envelope) {
	s.mu.Lock()
	h := s.hubLocked()
	h.seq++
	env.Seq = h.seq
	data, err := json.Marshal(env)
	if err != nil {
		s.mu.Unlock()
		return
	}
	h.ring = append(h.ring, env)
	if len(h.ring) > h.ringCap {
		h.ring = append([]envelope(nil), h.ring[len(h.ring)-h.ringCap:]...)
	}
	var slow []*wsClientConn
	for c := range h.conns {
		if !s.canReceive(c.user, env) {
			continue
		}
		if env.Conversation != "" && c.filter != nil && !c.filter[env.Conversation] {
			continue
		}
		select {
		case c.send <- data:
		default:
			slow = append(slow, c)
			delete(h.conns, c)
		}
	}
	s.mu.Unlock()
	for _, c := range slow {
		c.drop(1013, "slow consumer; reconnect and resume")
	}
}

// canReceive: targeted envelopes reach the owning account's
// connections and machine. read-shaped envelopes
// (event/users/conversations/status) for another account also
// reach admin accounts (read-only mirror; envelope user names
// the owner so clients filter by view). mark_read/send_state
// never mirror, and no other cross-account delivery exists.
func (s *Server) canReceive(user string, env envelope) bool {
	if env.target == "" || user == env.target || user == "machine" {
		return true
	}
	if !s.isAdmin(user) {
		return false
	}
	switch env.Type {
	case "event", "users", "conversations", "status":
		return true
	}
	return false
}

// PublishEvent: conversation event (irc event shape as-is).
func (s *Server) PublishEvent(conversation string, event any) {
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	owner := s.ownerOfConversation(conversation)
	s.publish(envelope{Type: "event", Conversation: conversation, Event: raw,
		User: owner, target: owner})
}

// PublishUsers: channel-scoped users snapshot on change.
func (s *Server) PublishUsers(conversation string, users any) {
	raw, err := json.Marshal(users)
	if err != nil {
		return
	}
	owner := s.ownerOfConversation(conversation)
	s.publish(envelope{Type: "users", Conversation: conversation, Users: raw,
		User: owner, target: owner})
}

// PublishConversations: the conversation list changed. f27:
// each known user gets their own list, targeted.
func (s *Server) PublishConversations() {
	for _, user := range s.knownUsers() {
		s.PublishConversationsFor(user)
	}
}

func (s *Server) PublishConversationsFor(user string) {
	s.publish(envelope{Type: "conversations", User: user,
		Conversations: s.conversationsFor(user), target: user})
}

// knownUsers: publish fan-out list (default first, deduped).
func (s *Server) knownUsers() []string {
	seen := map[string]bool{}
	var out []string
	for _, u := range append([]string{s.defaultUser()}, s.opts.KnownUsers...) {
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// PublishStatus: daemon status delta, per-user servers list
// (f27): each known user gets their scoped status.
func (s *Server) PublishStatus() {
	for _, user := range s.knownUsers() {
		st := s.statusFor(user)
		s.publish(envelope{Type: "status", Status: &st, User: user, target: user})
	}
}

// PublishSendState: queue lifecycle for a client-published
// message (f22 persistent queue publishes the same shape).
func (s *Server) PublishSendState(clientID, state string) {
	s.PublishSendStateFor(s.defaultUser(), clientID, state)
}

func (s *Server) PublishSendStateFor(user, clientID, state string) {
	s.publish(envelope{Type: "send_state", ClientID: clientID,
		State: state, User: user, target: user})
}

// MarkRead returns a user's stored marker for a conversation
// (legacy alias ids canonicalize, f27 migration).
func (s *Server) MarkRead(user, conversation string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hubLocked().markRead[user][s.canonicalConversation(conversation)]
}

// originAllowed: no Origin (tui/machine) ok; browser Origin must
// be casuconsulto.click or a subdomain. cookie-authenticated ws
// is not a public api; this is the csrf-shaped guard.
func originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "casuconsulto.click" ||
		strings.HasSuffix(host, ".casuconsulto.click")
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	// auth before upgrade completes (spec): authed wrapper ran
	// already; origin next, then handshake.
	if !originAllowed(r) {
		writeJSON(w, 403, map[string]any{"ok": false, "error": "origin not allowed"})
		return
	}
	ws, err := upgradeWS(w, r)
	if err != nil {
		return
	}
	bufSize := s.opts.ConnBuffer
	if bufSize <= 0 {
		bufSize = 128
	}
	id := s.authedIdentityFull(r)
	c := &wsClientConn{ws: ws, send: make(chan []byte, bufSize),
		done: make(chan struct{}), user: id.user, scopes: id.scopes}

	// register + hello + replay atomically w.r.t. publish, so
	// no envelope is missed or duplicated across the seam.
	s.mu.Lock()
	h := s.hubLocked()
	h.conns[c] = true
	hello := s.helloEnvelopeLocked(h, c.user)
	hello.User = c.user
	helloData, _ := json.Marshal(hello)
	c.send <- helloData
	if raw := r.URL.Query().Get("last_seq"); raw != "" {
		if last, err := strconv.ParseUint(raw, 10, 64); err == nil {
			s.replayLocked(h, c, last)
		}
	}
	s.mu.Unlock()

	go s.wsWriter(c)
	s.wsReader(c)
	s.mu.Lock()
	delete(s.hubLocked().conns, c)
	s.mu.Unlock()
	c.drop(1000, "")
}

func (s *Server) helloEnvelopeLocked(h *hub, user string) envelope {
	st := s.statusFor(user)
	convs := s.conversationsFor(user)
	markerUser := user
	if user == "machine" {
		markerUser = s.defaultUser()
	}
	mr := make(map[string]string, len(h.markRead[markerUser]))
	for k, v := range h.markRead[markerUser] {
		mr[k] = v
	}
	env := envelope{Type: "hello", Seq: h.seq, Status: &st,
		Conversations: convs, MarkRead: mr}
	if state, ok := s.layoutStateFor(user); ok {
		env.StateDocs = &state
	}
	return env
}

// replayLocked queues ring envelopes after last, or a resync
// envelope when the gap can't be covered. caller holds s.mu and
// c is registered; queueing is non-blocking (buffer sized for
// hello+replay is the caller's ConnBuffer choice; overflow
// drops to resync-on-reconnect via slow-consumer path).
func (s *Server) replayLocked(h *hub, c *wsClientConn, last uint64) {
	if last == h.seq {
		return
	}
	covered := last < h.seq && len(h.ring) > 0 &&
		h.ring[0].Seq <= last+1
	if !covered {
		data, _ := json.Marshal(s.resyncEnvelopeLocked(h, c.user,
			"last_seq outside replay buffer"))
		select {
		case c.send <- data:
		default:
		}
		return
	}
	for _, env := range h.ring {
		if env.Seq <= last {
			continue
		}
		if !s.canReceive(c.user, env) {
			continue
		}
		data, err := json.Marshal(env)
		if err != nil {
			continue
		}
		select {
		case c.send <- data:
		default:
			// replay overflow: resync is the honest answer
			data, _ := json.Marshal(s.resyncEnvelopeLocked(h, c.user,
				"replay overflow"))
			select {
			case c.send <- data:
			default:
			}
			return
		}
	}
}

// resyncEnvelopeLocked: a resume gap resyncs state docs too,
// not just conversations (STATE-STORE.md).
func (s *Server) resyncEnvelopeLocked(h *hub, user, reason string) envelope {
	env := envelope{Type: "resync", Seq: h.seq, Reason: reason}
	if state, ok := s.layoutStateFor(user); ok {
		env.StateDocs = &state
	}
	return env
}

func (s *Server) wsWriter(c *wsClientConn) {
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-c.done:
			return
		case data := <-c.send:
			if err := c.ws.writeText(data); err != nil {
				c.drop(1006, "")
				return
			}
		case <-ping.C:
			if err := c.ws.writeFrame(wsOpPing, []byte("hb")); err != nil {
				c.drop(1006, "")
				return
			}
		}
	}
}

type clientMessage struct {
	Type          string   `json:"type"`
	ClientID      string   `json:"client_id"`
	Conversation  string   `json:"conversation"`
	Conversations []string `json:"conversations"`
	Text          string   `json:"text"`
	Kind          string   `json:"kind"`
	Action        string   `json:"action"`
	EventID       string   `json:"event_id"`
}

func (s *Server) wsReader(c *wsClientConn) {
	limit := s.opts.PublishLimitPerMinute
	if limit <= 0 {
		limit = 120
	}
	windowStart := time.Now()
	count := 0
	for {
		data, err := c.ws.readMessage()
		if err != nil {
			return
		}
		var msg clientMessage
		if json.Unmarshal(data, &msg) != nil {
			s.sendEnv(c, envelope{Type: "error", Error: "bad json"})
			continue
		}
		switch msg.Type {
		case "ping":
			s.sendEnv(c, envelope{Type: "pong"})
		case "subscribe":
			s.mu.Lock()
			if len(msg.Conversations) == 0 ||
				(len(msg.Conversations) == 1 && msg.Conversations[0] == "*") {
				c.filter = nil
			} else {
				c.filter = map[string]bool{}
				for _, id := range msg.Conversations {
					c.filter[id] = true
				}
			}
			s.mu.Unlock()
			s.sendEnv(c, envelope{Type: "subscribed", Filter: msg.Conversations})
		case "mark_read":
			if msg.Conversation == "" || msg.EventID == "" {
				s.sendEnv(c, envelope{Type: "error", Error: "mark_read needs conversation + event_id"})
				continue
			}
			if !s.authorizeConversation(c.user, msg.Conversation) {
				s.sendEnv(c, envelope{Type: "error", Error: "forbidden"})
				continue
			}
			owner := s.ownerOfConversation(msg.Conversation)
			canonical := s.canonicalConversation(msg.Conversation)
			// f22: journal before broadcast; a persist failure
			// refuses rather than syncing a marker that would
			// vanish on restart.
			if s.opts.OnMarkRead != nil {
				canon, err := s.opts.OnMarkRead(owner, msg.Conversation, msg.EventID)
				if err != nil {
					s.sendEnv(c, envelope{Type: "error",
						Error: "mark_read not persisted: " + err.Error()})
					continue
				}
				if canon != "" {
					canonical = canon
				}
			}
			s.mu.Lock()
			h := s.hubLocked()
			if h.markRead[owner] == nil {
				h.markRead[owner] = map[string]string{}
			}
			h.markRead[owner][canonical] = msg.EventID
			s.mu.Unlock()
			// broadcast to the owner's devices incl sender.
			s.publish(envelope{Type: "mark_read", User: owner,
				Conversation: canonical, EventID: msg.EventID,
				target: owner})
		case "message", "control":
			if !hasScope(c.scopes, scopeIRCWrite) {
				s.sendEnv(c, envelope{Type: "error", ClientID: msg.ClientID,
					Error: "missing scope " + scopeIRCWrite})
				continue
			}
			// per-connection publish rate limit
			now := time.Now()
			if now.Sub(windowStart) >= time.Minute {
				windowStart, count = now, 0
			}
			count++
			if count > limit {
				s.sendEnv(c, envelope{Type: "error", ClientID: msg.ClientID,
					Error: "publish rate limited"})
				continue
			}
			if !s.authorizeConversation(c.user, msg.Conversation) {
				s.sendEnv(c, envelope{Type: "error", ClientID: msg.ClientID,
					Error: "forbidden"})
				continue
			}
			// f29 per-user flood cap, shared with the api path
			if ok, _ := s.allowUserPublish(c.user, msg.Type == "control"); !ok {
				s.sendEnv(c, envelope{Type: "error", ClientID: msg.ClientID,
					Error: "rate limited (per-user flood cap)"})
				continue
			}
			if s.opts.OnCommand == nil {
				s.sendEnv(c, envelope{Type: "error", ClientID: msg.ClientID,
					Error: "publishing not wired"})
				continue
			}
			err := s.opts.OnCommand(Command{
				Type: msg.Type, ClientID: msg.ClientID,
				Conversation: msg.Conversation, Text: msg.Text,
				Kind: msg.Kind, Action: msg.Action, User: c.user,
				Source: "ws",
			})
			if err != nil {
				s.sendEnv(c, envelope{Type: "error", ClientID: msg.ClientID,
					Error: err.Error()})
				continue
			}
			ok := true
			s.sendEnv(c, envelope{Type: "ack", ClientID: msg.ClientID, OK: &ok})
		default:
			s.sendEnv(c, envelope{Type: "error", ClientID: msg.ClientID,
				Error: "unknown type"})
		}
	}
}

func (s *Server) sendEnv(c *wsClientConn, env envelope) {
	data, err := json.Marshal(env)
	if err != nil {
		return
	}
	select {
	case c.send <- data:
	default:
		c.drop(1013, "slow consumer; reconnect and resume")
	}
}

// closeAllConns drops every ws conn (server shutdown; hijacked
// conns aren't closed by http.Server.Shutdown).
func (s *Server) closeAllConns() {
	s.mu.Lock()
	conns := make([]*wsClientConn, 0)
	if s.hub != nil {
		for c := range s.hub.conns {
			conns = append(conns, c)
		}
		s.hub.conns = map[*wsClientConn]bool{}
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.drop(1001, "server shutting down")
	}
}
