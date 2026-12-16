package complete

// f34 slice 2: whole-reply suggestion. empty/near-empty composer
// + recent conversation context (assembled server-side by the
// apiserver from the recent ring / archive — never a client
// transcript) -> one suggested reply in the session user's voice.
// retrieval: the user's own past messages similar to the recent
// other-party context (+ channel topic) become few-shot voice
// examples, same tf-idf index as the ghost. deliberate press, so
// the model cap is seconds (ReplyTimeout, default 6s); timeout /
// down / no model is an empty suggestion — a verbatim past
// message is not a reply to this conversation, so there is no
// retrieval fallback here. the suggestion is never sent and
// never ledgered; acceptance only edits the composer.

import (
	"context"
	"strings"
)

// ContextMessage is one recent conversation line, oldest first.
// Own marks the session user's own lines (echo or own nick).
type ContextMessage struct {
	Nick string
	Text string
	Own  bool
}

// replyMaxTokens: a whole chat reply, still one irc line.
const replyMaxTokens = 64

// tokenModel is the optional model-leg extension for a bigger
// token budget than the ghost's 16. models without it get the
// plain Complete call (and its own default budget).
type tokenModel interface {
	CompleteTokens(ctx context.Context, user, prompt string, maxTokens int) (string, error)
}

// Reply serves one whole-reply suggestion for the session user.
// seed is the near-empty composer text ("" normally); the
// returned completion is the whole reply, seed included. never
// errors: every failure is an empty completion with a reason.
func (s *Service) Reply(ctx context.Context, user, seed, topic string, msgs []ContextMessage) Result {
	if s.killSwitch {
		return Result{Source: "none", Reason: "kill_switch"}
	}
	if !s.Enabled(user) {
		return Result{Source: "none", Reason: "disabled"}
	}
	other := 0
	var query strings.Builder
	if topic != "" {
		query.WriteString(topic)
		query.WriteByte(' ')
	}
	for _, m := range msgs {
		if !m.Own && strings.TrimSpace(m.Text) != "" {
			other++
			query.WriteString(m.Text)
			query.WriteByte(' ')
		}
	}
	if other == 0 {
		return Result{Source: "none", Reason: "no_context"}
	}
	if !s.allowReplyRate(user) || !s.allowRate(user) {
		return Result{Source: "none", Reason: "rate_limited"}
	}
	if s.model == nil {
		return Result{Source: "none", Reason: "unavailable"}
	}
	s.mu.Lock()
	uc := s.corpora[user]
	s.mu.Unlock()
	var hits []Hit
	if uc != nil {
		hits = uc.index.Search(query.String(), 4)
	}
	prompt := BuildReplyPrompt(seed, topic, msgs, hits)
	mctx, cancel := context.WithTimeout(ctx, s.replyTimeout)
	var raw string
	var err error
	if tm, ok := s.model.(tokenModel); ok {
		raw, err = tm.CompleteTokens(mctx, user, prompt, replyMaxTokens)
	} else {
		raw, err = s.model.Complete(mctx, user, prompt)
	}
	cancel()
	if err != nil {
		return Result{Source: "none", Reason: "empty"}
	}
	if trimmed := TrimReply(raw, seed); trimmed != "" {
		return Result{Completion: trimmed, Source: "model"}
	}
	return Result{Source: "none", Reason: "empty"}
}

// BuildReplyPrompt: voice examples + transcript + output-only
// contract. own lines render as "you:" so the model knows which
// side it is writing for; other nicks stay named.
func BuildReplyPrompt(seed, topic string, msgs []ContextMessage, hits []Hit) string {
	var b strings.Builder
	b.WriteString("write the next chat message for this person, in their voice. examples they sent:\n")
	for _, h := range hits {
		b.WriteString("- ")
		b.WriteString(h.Text)
		b.WriteByte('\n')
	}
	if topic != "" {
		b.WriteString("\nchannel topic: ")
		b.WriteString(topic)
		b.WriteByte('\n')
	}
	b.WriteString("\nconversation so far:\n")
	for _, m := range msgs {
		if m.Own {
			b.WriteString("you: ")
		} else {
			b.WriteString(m.Nick)
			b.WriteString(": ")
		}
		b.WriteString(m.Text)
		b.WriteByte('\n')
	}
	b.WriteString("\noutput only the one reply message they would send next, matching the examples' casing and style. write a new message for this conversation; do not repeat an example verbatim. no quotes, no name prefix, no explanation.\n")
	if strings.TrimSpace(seed) != "" {
		b.WriteString("the reply starts with: ")
		b.WriteString(seed)
		b.WriteByte('\n')
	}
	b.WriteString("reply:")
	return b.String()
}

// TrimReply gates model output to one chat message: first line,
// surrounding quotes and a "you:"/"reply:" label stripped,
// whitespace collapsed, paste-length capped (320 chars / 48
// words, the corpus bounds), seed prefix restored if the model
// dropped it.
func TrimReply(raw, seed string) string {
	s := raw
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "\"'`"))
	for _, label := range []string{"you:", "reply:"} {
		if strings.HasPrefix(strings.ToLower(s), label) {
			s = strings.TrimSpace(s[len(label):])
			break
		}
	}
	s = spaceRe.ReplaceAllString(s, " ")
	if s == "" {
		return ""
	}
	if seed = strings.TrimSpace(seed); seed != "" &&
		!strings.HasPrefix(strings.ToLower(s), strings.ToLower(seed)) {
		s = seed + " " + s
	}
	words := strings.Fields(s)
	if len(words) > 48 {
		words = words[:48]
		s = strings.Join(words, " ")
	}
	if len(s) > 320 {
		s = strings.TrimSpace(s[:320])
		if i := strings.LastIndexByte(s, ' '); i > 0 {
			s = s[:i]
		}
	}
	return s
}

// OwnNicks: the user's configured irc nicks (corpus archive
// sources), for marking own lines in server-side context.
func (s *Service) OwnNicks(user string) []string {
	src, ok := s.sources[user]
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, a := range src.Archives {
		if a.Nick != "" && !seen[strings.ToLower(a.Nick)] {
			seen[strings.ToLower(a.Nick)] = true
			out = append(out, a.Nick)
		}
	}
	return out
}
