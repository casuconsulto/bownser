package apiserver

// f29 tacitus drive api gaps: REST join/part (ws control existed;
// programmatic drivers get plain http), the oz-held kill switch,
// and per-user flood caps. send/history/search/status already
// existed f23/f27-scoped; this file is only the missing surface.
//
// conduct defaults these caps encode (SPEC f29): tacitus speaks
// when mentioned or in dm, explicit agent, privacy boundary,
// flood caps, oz mute/kill. caps are per acting user across api
// + ws publishes, so no transport dodges them; the send queue's
// 700ms line pacing stays the wire-level floor underneath.

import (
	"encoding/json"
	"errors"
	"net/http"
)

// ErrUnknownUser: kill switch target has no session/config.
var ErrUnknownUser = errors.New("unknown user")

const (
	defaultSendLimitPerMinute    = 60
	defaultControlLimitPerMinute = 20
)

// allowUserPublish is the f29 per-user flood cap. message sends
// and control actions (join/part/...) have separate buckets;
// machine is capped as its own user (operator tooling included).
func (s *Server) allowUserPublish(user string, control bool) (bool, int) {
	if control {
		limit := s.opts.ControlLimitPerMinute
		if limit <= 0 {
			limit = defaultControlLimitPerMinute
		}
		return s.limiter.allow("ctl:"+user, limit)
	}
	limit := s.opts.SendLimitPerMinute
	if limit <= 0 {
		limit = defaultSendLimitPerMinute
	}
	return s.limiter.allow("send:"+user, limit)
}

func rateLimited(w http.ResponseWriter, retry int) {
	if retry > 0 {
		w.Header().Set("Retry-After", itoa(int64(retry)))
	}
	writeJSON(w, 429, map[string]any{
		"ok": false, "error": "rate limited (per-user flood cap)",
		"retry_after_sec": retry,
	})
}

// handleJoinPart: POST /join|/part {conversation, reason?}.
// scoped like /send: a user joins/parts only as themselves
// (machine excepted). routes through the same OnCommand control
// seam as ws, source=api, so journaling + channel persistence
// (daemon side) behave identically.
func (s *Server) handleJoinPart(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := s.authedUser(r)
		var body struct {
			Conversation string `json:"conversation"`
			Reason       string `json:"reason"`
			ClientID     string `json:"client_id"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
		if dec.Decode(&body) != nil || body.Conversation == "" {
			writeJSON(w, 400, map[string]any{"ok": false,
				"error": "conversation required"})
			return
		}
		if !s.authorizeConversation(user, body.Conversation) {
			forbidden(w)
			return
		}
		if ok, retry := s.allowUserPublish(user, true); !ok {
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
			Type: "control", ClientID: clientID,
			Conversation: body.Conversation, Text: body.Reason,
			Action: action, User: user, Source: "api",
		})
		if err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{
			"ok": true, "client_id": clientID,
			"conversation": body.Conversation, "action": action,
		})
	}
}

// handleUserState is the f29 kill switch: POST /user-state
// {user, enabled}. oz (primary session) and machine hold it; a
// user can never flip themselves or anyone else. disable drops
// the connection, config retained; enable reconnects + rejoins
// the persisted channel set (daemon side).
func (s *Server) handleUserState(w http.ResponseWriter, r *http.Request) {
	actor := s.authedUser(r)
	if actor != "machine" && actor != s.primaryUser() {
		forbidden(w)
		return
	}
	var body struct {
		User    string `json:"user"`
		Enabled *bool  `json:"enabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	if dec.Decode(&body) != nil || body.User == "" || body.Enabled == nil {
		writeJSON(w, 400, map[string]any{"ok": false,
			"error": "user + enabled (explicit bool) required"})
		return
	}
	if s.opts.OnUserState == nil {
		writeJSON(w, 503, map[string]any{"ok": false, "error": "user-state not wired"})
		return
	}
	if err := s.opts.OnUserState(actor, body.User, *body.Enabled); err != nil {
		if errors.Is(err, ErrUnknownUser) {
			writeJSON(w, 404, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "user": body.User, "enabled": *body.Enabled,
	})
}
