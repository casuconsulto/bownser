package apiserver

// f34 slice 1: POST /complete (inline ghost) + /complete/prefs
// (per-user opt-in, default off). session-user scoped: the corpus
// served is always the acting user's own; naming another user or
// another user's conversation is 403, machine has no corpus.
// model timeout/down is an empty completion, never an error to
// typing. completion requests are not ledgered (not sends).
//
// slice 2: mode:"reply" — whole-reply suggestion for an empty /
// near-empty composer. context decision (dec 16 2026): server-
// side, never a client transcript. the daemon already holds the
// authoritative, user-scoped tail (recent ring) and archive;
// a client-sent transcript could be fabricated, stale, or
// another user's, and would need its own trust rules for zero
// gain. the client sends only {conversation, prefix, mode};
// any context field in the body is ignored. context = last 12
// privmsg/action lines merged from recent ring + archive history
// (archive covers a fresh brain restart, ring covers archive
// lag), art/join/part/etc dropped, own lines marked by echo or
// the user's configured nick, channel topic rides along for
// retrieval. reply is a write-side surface: authorizeConversation
// (own conversation only), so oz's read-only tacitus view (f31)
// cannot mint reply suggestions as tacitus.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/casuconsulto/bownser/go/internal/complete"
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
	if body.Mode != "" && body.Mode != "inline" && body.Mode != "reply" {
		// refuse loudly rather than silently ghosting in the
		// wrong mode.
		writeJSON(w, 400, map[string]any{"ok": false,
			"error": "mode not supported (inline|reply)"})
		return
	}
	if body.Mode == "reply" {
		if body.Conversation == "" {
			// server-side context needs a conversation to read
			writeJSON(w, 400, map[string]any{"ok": false,
				"error": "conversation required for reply mode"})
			return
		}
		if len(strings.TrimSpace(body.Prefix)) > 40 {
			// near-empty seed only; a real draft is inline's job
			writeJSON(w, 400, map[string]any{"ok": false,
				"error": "reply prefix too long (empty composer)"})
			return
		}
	} else if len(body.Prefix) > 1000 {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "prefix too long"})
		return
	}
	if s.opts.Complete == nil {
		writeJSON(w, 200, map[string]any{"ok": true,
			"completion": "", "source": "none", "reason": "unavailable"})
		return
	}
	var res complete.Result
	if body.Mode == "reply" {
		topic, msgs := s.replyContext(r.Context(), user, body.Conversation)
		res = s.opts.Complete.Reply(r.Context(), user, body.Prefix, topic, msgs)
	} else {
		res = s.opts.Complete.Complete(r.Context(), user, body.Prefix)
	}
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

// replyContextRow is the shared recent-ring / archive row shape.
type replyContextRow struct {
	TS    float64 `json:"ts"`
	Type  string  `json:"type"`
	Nick  string  `json:"nick"`
	Text  string  `json:"text"`
	IsArt bool    `json:"is_art"`
	Echo  bool    `json:"echo"`
}

const (
	replyContextLines = 12 // transcript lines fed to the model
	replyContextFetch = 40 // rows pulled per source before filtering
)

// replyContext assembles the server-side transcript for one
// conversation the acting user owns (already authorized).
// recent ring + archive history merged and deduped; either
// source alone is enough, both down/empty = no context (the
// service answers empty/no_context, never an error).
func (s *Server) replyContext(ctx context.Context, user, conversation string) (string, []complete.ContextMessage) {
	var rows []replyContextRow
	if provider, ok := s.opts.State.(RecentProvider); ok {
		if raw, found := provider.Recent(conversation, replyContextFetch); found {
			if data, err := json.Marshal(raw); err == nil {
				var recent []replyContextRow
				if json.Unmarshal(data, &recent) == nil {
					rows = append(rows, recent...)
				}
			}
		}
	}
	if s.opts.Archive != nil {
		actx, cancel := context.WithTimeout(ctx, 2*time.Second)
		page, err := s.opts.Archive.History(actx, conversation, 0, false, replyContextFetch)
		cancel()
		if err == nil {
			for _, raw := range page.Messages {
				var row replyContextRow
				if json.Unmarshal(raw, &row) == nil {
					rows = append(rows, row)
				}
			}
		}
	}
	seen := map[string]bool{}
	uniq := rows[:0]
	for _, row := range rows {
		// ts distinguishes a legitimately repeated line; the
		// same line in ring + archive shares its ts and dedupes
		key := fmt.Sprintf("%.3f\x00%s\x00%s", row.TS, row.Nick, row.Text)
		if seen[key] {
			continue
		}
		seen[key] = true
		uniq = append(uniq, row)
	}
	rows = uniq
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].TS < rows[j].TS })

	topic := ""
	for _, c := range s.conversationsFor(user) {
		if c.ID == conversation || c.ID == s.canonicalConversation(conversation) {
			topic = c.Topic
			break
		}
	}
	own := map[string]bool{}
	if s.opts.Complete != nil {
		for _, nick := range s.opts.Complete.OwnNicks(user) {
			own[strings.ToLower(nick)] = true
		}
	}
	var msgs []complete.ContextMessage
	for _, row := range rows {
		if row.Type == "topic" && strings.TrimSpace(row.Text) != "" {
			topic = row.Text // freshest topic row wins
			continue
		}
		if row.IsArt || (row.Type != "privmsg" && row.Type != "action") {
			continue
		}
		text := strings.TrimSpace(row.Text)
		if text == "" || row.Nick == "" {
			continue
		}
		if r := []rune(text); len(r) > 320 {
			text = string(r[:320])
		}
		msgs = append(msgs, complete.ContextMessage{
			Nick: row.Nick, Text: text,
			Own: row.Echo || own[strings.ToLower(row.Nick)],
		})
	}
	if len(msgs) > replyContextLines {
		msgs = msgs[len(msgs)-replyContextLines:]
	}
	if r := []rune(topic); len(r) > 200 {
		topic = string(r[:200])
	}
	return strings.TrimSpace(topic), msgs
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
