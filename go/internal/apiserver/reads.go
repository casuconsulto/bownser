package apiserver

// f23 granular read endpoints (phase 1.5): conversations (f20),
// channel list, users+modes snapshot-on-request, history, search,
// status/health. decisions, labeled:
//
//   - conversation ids are opaque query params
//     (?conversation=irc:<server>:<channel>), never path
//     segments: f27's final shape irc:<user>:<server>:<channel>
//     is then additive — same paths/params, longer id, daemon
//     resolver learns the user segment.
//   - history/search proxy the python archive service
//     (sqlite/fts5 on loopback, bearer ARCHIVE_TOKEN) rather
//     than reading sqlite from go: a sqlite driver (modernc
//     dep tree / mattn cgo) would break the zero-dep static
//     binary, and fts + ndjson tail-import freshness are
//     already the archive service's job. message rows pass
//     through raw (archive shape incl art_lines preserved).
//   - paged + bounded: history limit default 100 max 200,
//     search default 50 max 100 (archive caps); over-max
//     clamps, invalid refuses 400. cursor is before_ts
//     (strictly older), next_before_ts echoed when has_more.
//   - auth-first like every f20 route; unauthed never reaches
//     state or archive. f20 general rate limit covers these.
//   - snapshots-on-request replace users-dirty ingest shipping
//     only at f24 web migration; kv contract untouched here.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// User is one users-snapshot row (channelstate shape).
type User struct {
	Nick   string `json:"nick"`
	Modes  string `json:"modes"`
	Prefix string `json:"prefix"`
}

// UserLister is the optional State extension for /users.
// found=false = unknown conversation (404), distinct from a
// known conversation with nobody in it yet.
type UserLister interface {
	Users(conversation string) ([]User, bool)
}

// Page is one history/search page; messages raw archive rows.
type Page struct {
	Messages []json.RawMessage
	HasMore  bool
}

var (
	// ErrUnknownConversation: id doesn't resolve on this daemon.
	ErrUnknownConversation = errors.New("unknown conversation")
	// ErrArchiveUnavailable: archive unconfigured/down/refusing.
	// detail stays server-side; clients get a flat 503.
	ErrArchiveUnavailable = errors.New("archive unavailable")
)

// Archive is the history/search backend (archive service proxy
// in production; see archiveclient.go).
type Archive interface {
	History(ctx context.Context, conversation string, beforeTS float64, hasBefore bool, limit int) (Page, error)
	Search(ctx context.Context, pred SearchPredicate, conversation string, beforeTS float64, hasBefore bool, limit int) (Page, error)
	Health(ctx context.Context) (map[string]any, error)
}

const (
	historyDefaultLimit = 100
	historyMaxLimit     = 200
	searchDefaultLimit  = 50
	searchMaxLimit      = 100
	maxQueryLen         = 512
)

func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	view, ok := s.viewUser(w, r)
	if !ok {
		return
	}
	chans := []Conversation{}
	{
		for _, c := range s.conversationsFor(view) {
			if !c.DM {
				chans = append(chans, c)
			}
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "channels": chans, "view_user": view})
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	conv := r.URL.Query().Get("conversation")
	if conv == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "conversation required"})
		return
	}
	if !s.authorizeReadConversation(s.authedUser(r), conv) {
		forbidden(w)
		return
	}
	lister, ok := s.opts.State.(UserLister)
	if !ok {
		writeJSON(w, 503, map[string]any{"ok": false, "error": "users unavailable"})
		return
	}
	users, found := lister.Users(conv)
	if !found {
		writeJSON(w, 404, map[string]any{"ok": false, "error": "unknown conversation"})
		return
	}
	if users == nil {
		users = []User{}
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "conversation": conv,
		"users": users, "count": len(users),
	})
}

// pageParams parses limit/before_ts; ok=false already wrote 400.
func pageParams(w http.ResponseWriter, r *http.Request, def, max int) (limit int, beforeTS float64, hasBefore, ok bool) {
	limit = def
	q := r.URL.Query()
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad limit"})
			return 0, 0, false, false
		}
		limit = min(n, max)
	}
	if raw := q.Get("before_ts"); raw != "" {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f < 0 {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad before_ts"})
			return 0, 0, false, false
		}
		beforeTS, hasBefore = f, true
	}
	return limit, beforeTS, hasBefore, true
}

// nextCursor extracts the paging cursor: oldest row's ts.
// history pages ascend (oldest first), search descends
// (oldest last).
func nextCursor(page Page, ascending bool) (float64, bool) {
	if !page.HasMore || len(page.Messages) == 0 {
		return 0, false
	}
	raw := page.Messages[len(page.Messages)-1]
	if ascending {
		raw = page.Messages[0]
	}
	var row struct {
		TS float64 `json:"ts"`
	}
	if json.Unmarshal(raw, &row) != nil || row.TS <= 0 {
		return 0, false
	}
	return row.TS, true
}

func (s *Server) archiveError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrUnknownConversation) {
		writeJSON(w, 404, map[string]any{"ok": false, "error": "unknown conversation"})
		return
	}
	if s.opts.Logf != nil {
		s.opts.Logf("api: archive read failed: %v", err)
	}
	writeJSON(w, 503, map[string]any{"ok": false, "error": "archive unavailable"})
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	conv := r.URL.Query().Get("conversation")
	if conv == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "conversation required"})
		return
	}
	if !s.authorizeReadConversation(s.authedUser(r), conv) {
		forbidden(w)
		return
	}
	limit, beforeTS, hasBefore, ok := pageParams(w, r, historyDefaultLimit, historyMaxLimit)
	if !ok {
		return
	}
	if s.opts.Archive == nil {
		s.archiveError(w, ErrArchiveUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	page, err := s.opts.Archive.History(ctx, conv, beforeTS, hasBefore, limit)
	if err != nil {
		s.archiveError(w, err)
		return
	}
	msgs := page.Messages
	if msgs == nil {
		msgs = []json.RawMessage{}
	}
	body := map[string]any{
		"ok": true, "conversation": conv, "messages": msgs,
		"has_more": page.HasMore, "limit": limit,
	}
	if cursor, ok := nextCursor(page, true); ok {
		body["next_before_ts"] = cursor
	}
	writeJSON(w, 200, body)
}

// handleSearch: legacy GET ?q=, GET ?predicate=<json>, or
// POST {q?, predicate?, conversation?, before_ts?, limit?}.
// Structured predicate fields as data (predicate.go), unknown
// fields reject, applied daemon-side before limit.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	var pred SearchPredicate
	conv := r.URL.Query().Get("conversation")
	limit, beforeTS, hasBefore, ok := pageParams(w, r, searchDefaultLimit, searchMaxLimit)
	if !ok {
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			Q            string           `json:"q"`
			Predicate    *SearchPredicate `json:"predicate"`
			Conversation string           `json:"conversation"`
			BeforeTS     *float64         `json:"before_ts"`
			Limit        *int             `json:"limit"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad search body"})
			return
		}
		if body.Predicate != nil {
			pred = *body.Predicate
		}
		if body.Q != "" {
			pred.Q = body.Q
		}
		if body.Conversation != "" {
			conv = body.Conversation
		}
		if body.BeforeTS != nil {
			if *body.BeforeTS < 0 {
				writeJSON(w, 400, map[string]any{"ok": false, "error": "bad before_ts"})
				return
			}
			beforeTS, hasBefore = *body.BeforeTS, true
		}
		if body.Limit != nil {
			if *body.Limit < 1 {
				writeJSON(w, 400, map[string]any{"ok": false, "error": "bad limit"})
				return
			}
			limit = min(*body.Limit, searchMaxLimit)
		}
	} else {
		pred.Q = strings.TrimSpace(r.URL.Query().Get("q"))
		if raw := r.URL.Query().Get("predicate"); raw != "" {
			dec := json.NewDecoder(strings.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&pred); err != nil {
				writeJSON(w, 400, map[string]any{"ok": false, "error": "bad predicate"})
				return
			}
			if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
				pred.Q = q
			}
		}
	}
	pred.Q = strings.TrimSpace(pred.Q)
	if pred.Empty() {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "q or predicate required"})
		return
	}
	if err := pred.Validate(); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// search without a conversation searches the default
	// archive namespace; only admin/machine may do that.
	if conv == "" {
		if u := s.authedUser(r); u != "machine" && !s.isAdmin(u) {
			forbidden(w)
			return
		}
	} else if !s.authorizeReadConversation(s.authedUser(r), conv) {
		forbidden(w)
		return
	}
	if s.opts.Archive == nil {
		s.archiveError(w, ErrArchiveUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	page, err := s.opts.Archive.Search(ctx, pred, conv, beforeTS, hasBefore, limit)
	if err != nil {
		s.archiveError(w, err)
		return
	}
	results := page.Messages
	if results == nil {
		results = []json.RawMessage{}
	}
	body := map[string]any{
		"ok": true, "q": pred.Q, "predicate": pred,
		"results": results, "has_more": page.HasMore, "limit": limit,
	}
	if conv != "" {
		body["conversation"] = conv
	}
	if cursor, ok := nextCursor(page, false); ok {
		body["next_before_ts"] = cursor
	}
	writeJSON(w, 200, body)
}

// RecentProvider is the optional State extension for /recent
// (f24): the daemon's in-memory tail per conversation, raw event
// shape. this is what a client renders on open — archive history
// lags the ndjson tail-import, kv's 500-window is gone, so the
// live tail needs a daemon-side source. found=false = unknown
// conversation (404).
type RecentProvider interface {
	Recent(conversation string, limit int) (any, bool)
}

func (s *Server) handleRecent(w http.ResponseWriter, r *http.Request) {
	conv := r.URL.Query().Get("conversation")
	if conv == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "conversation required"})
		return
	}
	if !s.authorizeReadConversation(s.authedUser(r), conv) {
		forbidden(w)
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad limit"})
			return
		}
		limit = min(n, 200)
	}
	provider, ok := s.opts.State.(RecentProvider)
	if !ok {
		writeJSON(w, 503, map[string]any{"ok": false, "error": "recent unavailable"})
		return
	}
	msgs, found := provider.Recent(conv, limit)
	if !found {
		writeJSON(w, 404, map[string]any{"ok": false, "error": "unknown conversation"})
		return
	}
	if msgs == nil {
		msgs = []any{}
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "conversation": conv, "messages": msgs,
	})
}
