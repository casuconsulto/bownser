package apiserver

// f34 slice 1: POST /complete (inline ghost) + /complete/prefs
// (per-user opt-in, default off). session-user scoped: the corpus
// served is always the acting user's own; naming another user or
// another user's conversation is 403, machine has no corpus.
// model timeout/down is an empty completion, never an error to
// typing. completion requests are not ledgered (not sends).

import (
	"encoding/json"
	"net/http"
)

func (s *Server) handleComplete(w http.ResponseWriter, r *http.Request) {
	user := s.authedUser(r)
	if user == "machine" {
		forbidden(w)
		return
	}
	var body struct {
		Conversation string `json:"conversation"`
		Prefix       string `json:"prefix"`
		Mode         string `json:"mode"`
		User         string `json:"user"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	if dec.Decode(&body) != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "bad request body"})
		return
	}
	if body.User != "" && body.User != user {
		forbidden(w)
		return
	}
	if body.Conversation != "" && !s.authorizeConversation(user, body.Conversation) {
		forbidden(w)
		return
	}
	if body.Mode != "" && body.Mode != "inline" {
		// reply mode is slice 2; refuse loudly rather than
		// silently ghosting in the wrong mode.
		writeJSON(w, 400, map[string]any{"ok": false,
			"error": "mode not supported yet (inline only)"})
		return
	}
	if len(body.Prefix) > 1000 {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "prefix too long"})
		return
	}
	if s.opts.Complete == nil {
		writeJSON(w, 200, map[string]any{"ok": true,
			"completion": "", "source": "none", "reason": "unavailable"})
		return
	}
	res := s.opts.Complete.Complete(r.Context(), user, body.Prefix)
	if res.Reason == "rate_limited" {
		w.Header().Set("Retry-After", "5")
		writeJSON(w, 429, map[string]any{"ok": false,
			"error": "rate limited", "completion": "", "source": "none"})
		return
	}
	out := map[string]any{"ok": true,
		"completion": res.Completion, "source": res.Source}
	if res.Reason != "" {
		out["reason"] = res.Reason
	}
	writeJSON(w, 200, out)
}

func (s *Server) handleCompletePrefs(w http.ResponseWriter, r *http.Request) {
	user := s.authedUser(r)
	if user == "machine" {
		forbidden(w)
		return
	}
	if s.opts.Complete == nil {
		writeJSON(w, 200, map[string]any{"ok": true,
			"enabled": false, "available": false, "user": user})
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			Enabled *bool  `json:"enabled"`
			User    string `json:"user"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if dec.Decode(&body) != nil || body.Enabled == nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "enabled required"})
			return
		}
		if body.User != "" && body.User != user {
			forbidden(w)
			return
		}
		if err := s.opts.Complete.SetEnabled(user, *body.Enabled); err != nil {
			writeJSON(w, 500, map[string]any{"ok": false, "error": "prefs persist failed"})
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true,
		"enabled":   s.opts.Complete.Enabled(user),
		"available": s.opts.Complete.Available(),
		"user":      user})
}
