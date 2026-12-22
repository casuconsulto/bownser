package apiserver

// state store endpoints (go/STATE-STORE.md): per-user typed
// documents, layout first. GET/PUT /state/layout, rev-checked
// writes, ws fan-out, hello/resync carry the current doc.
//
// auth: same contract as every endpoint (authed wrapper, 401
// before 404). writes are own-user only; machine/mcp tokens
// may read but never write (operator tooling is not a ui —
// the deck gets its own scoped token acting as its user, it
// does not share the mcp token). read-only view (?user=, f31
// mirror) renders with the *viewing* user's layout, so GET
// ignores ?user= for user tokens; machine may name a user.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/casuconsulto/bownser/go/internal/statestore"
)

const defaultStateWriteLimitPerMinute = 60

// stateSnapshot is the hello/resync shape: state:{layout:{rev,doc}}.
type stateSnapshot struct {
	Layout layoutSnapshot `json:"layout"`
}

type layoutSnapshot struct {
	Rev int64           `json:"rev"`
	Doc json.RawMessage `json:"doc"`
}

func snapshotOf(rec statestore.Record) stateSnapshot {
	doc := rec.Doc
	if doc == nil {
		doc = json.RawMessage("null")
	}
	return stateSnapshot{Layout: layoutSnapshot{Rev: rec.Rev, Doc: doc}}
}

// layoutStateFor returns the hello/resync state for a ws user.
// machine mirrors the default account (mark_read precedent).
// ok=false (store unwired or unreadable) omits state from the
// envelope rather than claiming rev 0; the client GETs and
// the error surfaces there.
func (s *Server) layoutStateFor(user string) (stateSnapshot, bool) {
	if s.opts.StateStore == nil {
		return stateSnapshot{}, false
	}
	if user == "machine" {
		user = s.defaultUser()
	}
	rec, err := s.opts.StateStore.Get(user)
	if err != nil {
		if s.opts.Logf != nil {
			s.opts.Logf("api: layout state for %s: %v", user, err)
		}
		return stateSnapshot{}, false
	}
	return snapshotOf(rec), true
}

// publishLayoutState fans an accepted write out to the user's
// sockets: {type:"state", name:"layout", rev, doc, client}
// with the usual monotonic seq. targeted like mark_read
// (owner + machine; admin mirror does not include state).
func (s *Server) publishLayoutState(user string, rec statestore.Record) {
	s.publish(envelope{
		Type: "state", Name: "layout", Rev: rec.Rev,
		Doc: rec.Doc, Client: rec.Client,
		User: user, target: user,
	})
}

func (s *Server) handleGetLayout(w http.ResponseWriter, r *http.Request) {
	user, kind := s.authedIdentity(r)
	if s.opts.StateStore == nil {
		writeJSON(w, 503, map[string]any{"ok": false, "error": "state store not wired"})
		return
	}
	target := user
	if kind == authMachine {
		// operator read: ?user= names the account, default
		// is the default account.
		target = r.URL.Query().Get("user")
		if target == "" {
			target = s.defaultUser()
		} else if !s.knownUser(target) {
			writeJSON(w, 404, map[string]any{"ok": false, "error": "unknown user"})
			return
		}
	}
	// user tokens: ?user= is the read-only view switch; the
	// viewing user's own layout is what renders (spec), so it
	// is ignored here — never another user's doc.
	rec, err := s.opts.StateStore.Get(target)
	if err != nil {
		if s.opts.Logf != nil {
			s.opts.Logf("api: layout get user=%s: %v", target, err)
		}
		writeJSON(w, 500, map[string]any{"ok": false, "error": "state store unavailable"})
		return
	}
	doc := rec.Doc
	if doc == nil {
		doc = json.RawMessage("null")
	}
	writeJSON(w, 200, map[string]any{"ok": true, "rev": rec.Rev, "doc": doc})
}

func (s *Server) knownUser(user string) bool {
	for _, u := range s.knownUsers() {
		if u == user {
			return true
		}
	}
	return false
}

func (s *Server) handlePutLayout(w http.ResponseWriter, r *http.Request) {
	user, kind := s.authedIdentity(r)
	if kind == authMachine || kind == authMCP {
		// read allowed, write refused: operator tooling is
		// not a ui.
		writeJSON(w, 403, map[string]any{"ok": false,
			"error": "machine/mcp tokens cannot write state"})
		return
	}
	if q := r.URL.Query().Get("user"); q != "" && q != user {
		// read-only view never writes, and writes are
		// own-user only.
		forbidden(w)
		return
	}
	if s.opts.StateStore == nil {
		writeJSON(w, 503, map[string]any{"ok": false, "error": "state store not wired"})
		return
	}
	limit := s.opts.StateWriteLimitPerMinute
	if limit <= 0 {
		limit = defaultStateWriteLimitPerMinute
	}
	if ok, retry := s.limiter.allow("state:"+user, limit); !ok {
		rateLimited(w, retry)
		return
	}
	var body struct {
		BaseRev *int64          `json:"base_rev"`
		Doc     json.RawMessage `json:"doc"`
		Client  string          `json:"client"`
	}
	// doc cap is 64KiB; the envelope around it is small.
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, statestore.MaxDocBytes+(16<<10)))
	if err := dec.Decode(&body); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "bad json body"})
		return
	}
	if body.BaseRev == nil || *body.BaseRev < 0 {
		writeJSON(w, 422, map[string]any{"ok": false,
			"error": "base_rev (non-negative integer) required"})
		return
	}
	if len(body.Doc) == 0 || string(body.Doc) == "null" {
		writeJSON(w, 422, map[string]any{"ok": false, "error": "doc required"})
		return
	}
	client := strings.TrimSpace(body.Client)
	if client == "" || len(client) > 64 ||
		strings.ContainsFunc(client, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		writeJSON(w, 422, map[string]any{"ok": false,
			"error": "client (short self-label, e.g. la.irc) required"})
		return
	}
	rec, err := s.opts.StateStore.Put(user, *body.BaseRev, body.Doc, client)
	if err != nil {
		var conflict *statestore.ConflictError
		var validation *statestore.ValidationError
		switch {
		case errors.As(err, &conflict):
			doc := conflict.Current.Doc
			if doc == nil {
				doc = json.RawMessage("null")
			}
			writeJSON(w, 409, map[string]any{
				"ok": false, "error": "stale base_rev",
				"rev": conflict.Current.Rev, "doc": doc,
			})
		case errors.As(err, &validation):
			writeJSON(w, 422, map[string]any{"ok": false, "error": validation.Reason})
		default:
			if s.opts.Logf != nil {
				s.opts.Logf("api: layout put user=%s: %v", user, err)
			}
			writeJSON(w, 500, map[string]any{"ok": false, "error": "state store unavailable"})
		}
		return
	}
	s.publishLayoutState(user, rec)
	writeJSON(w, 200, map[string]any{"ok": true, "rev": rec.Rev})
}
