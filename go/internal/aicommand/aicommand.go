// package aicommand is the /ai command (hardchats -> tacitus, via
// bidipoqo), ported from bouncer/ai_command.py. oz types
// "/ai <prompt>" in hardchats; the daemon intercepts it in the
// outbox loop (it never reaches irc as chat), submits a freeform
// job to bidipoqo's machine endpoint declaring origin "hardchats"
// and chain {turn_cap: 3} (native chaining: the return contract
// lives in the worker prompt, not in templating here), polls
// GET {base}/status?id=<original job> keying off chain_state, and
// posts the settled result to the originating channel itself:
// first "ai task: <prompt>" (no tag -- oz's own query), a 2s
// pause, then the answer split into irc-sized lines each ending
// " -- tacitus". the worker never posts: payloads instructing it
// to send as oz were refused by its safety layer (dec 11-12 2026).
package aicommand

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// Origin is the bidipoqo source attribution every machine
	// submission declares (server validates 1-64 chars).
	Origin = "hardchats"
	// ChainTurnCap: worker turn, a main-agent needs turn,
	// verification/completion. the server enforces the cap and
	// its own chain deadline (3600s default).
	ChainTurnCap = 3
	// MaxSubmitText is the server-side cap on POST
	// /submit-machine text, in chars.
	MaxSubmitText = 20000
	// MaxEchoPrompt caps the prompt part of the "ai task:" echo
	// line so the whole line fits one irc line.
	MaxEchoPrompt = 400
	// MaxAnswerLine caps answer lines including the tag.
	MaxAnswerLine = 450
	// Tag ends every answer/failure line (oz's rule for anything
	// tacitus sends; the daemon sends raw irc, so it appends it
	// here and strips a trailing one to avoid doubling).
	Tag = " -- tacitus"
)

// stripTag removes a trailing " -- tacitus" (python _TAG_RE:
// \s+--\s*tacitus\s*$ case-insensitive). whitespace before the
// dashes is required; between dashes and name it is optional.
func stripTag(s string) string {
	trimmed := strings.TrimRightFunc(s, unicode.IsSpace)
	if len(trimmed) < len("tacitus") ||
		!strings.EqualFold(trimmed[len(trimmed)-len("tacitus"):], "tacitus") {
		return s
	}
	rest := strings.TrimRightFunc(
		trimmed[:len(trimmed)-len("tacitus")], unicode.IsSpace)
	if !strings.HasSuffix(rest, "--") {
		return s
	}
	before := rest[:len(rest)-2]
	if before == "" {
		return s
	}
	if r, _ := utf8.DecodeLastRuneInString(before); !unicode.IsSpace(r) {
		return s
	}
	return before
}

// Parse is parse_ai_command: (prompt, true) for an /ai command
// ("" prompt for a bare /ai), ("", false) when not a command.
// the prompt is stripped and a trailing tag removed; a prompt
// that is only the exact tag is empty too (python quirk: other
// spacings of a lone tag stay a real prompt).
func Parse(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 3 || !strings.EqualFold(trimmed[:3], "/ai") {
		return "", false
	}
	rest := trimmed[3:]
	if rest != "" {
		if r, _ := utf8.DecodeRuneInString(rest); !unicode.IsSpace(r) {
			return "", false // "/aix", "/air"
		}
	}
	prompt := strings.TrimSpace(stripTag(strings.TrimSpace(rest)))
	if strings.EqualFold(prompt, "-- tacitus") {
		return "", true
	}
	return prompt, true
}

// EchoLine is echo_line: the untagged "ai task: <prompt>" line,
// whitespace collapsed and truncated to fit one irc line.
func EchoLine(prompt string) string {
	flat := strings.Join(strings.Fields(prompt), " ")
	if runes := []rune(flat); len(runes) > MaxEchoPrompt {
		flat = strings.TrimRightFunc(
			string(runes[:MaxEchoPrompt-1]), unicode.IsSpace) + "…"
	}
	return "ai task: " + flat
}

// BuildPayload is build_ai_payload: just the plain request. no
// return-contract templating, no send instructions, no channel
// (the channel argument is kept for the caller's shape).
func BuildPayload(channel, prompt string) string {
	payload := "oz has a question/request:\n\n" + prompt + "\n\n" +
		"please take care of it (look things up if you need to). keep the\n" +
		"answer short, plain text, no markdown.\n"
	if n := utf8.RuneCountInString(payload); n > MaxSubmitText {
		// prompt is the only unbounded part; truncate it, keep the ask
		overflow := n - MaxSubmitText
		keep := max(0, utf8.RuneCountInString(prompt)-overflow-16)
		payload = strings.Replace(payload, prompt,
			string([]rune(prompt)[:keep])+"…[truncated]", 1)
	}
	return payload
}

// ExtractAnswer is extract_answer: native chaining shape first
// (top-level answer), then the legacy result's details.answer,
// then its summary. empty or non-string values do not count.
func ExtractAnswer(payload any) (string, bool) {
	m, ok := payload.(map[string]any)
	if !ok {
		return "", false
	}
	if answer, ok := m["answer"].(string); ok &&
		strings.TrimSpace(answer) != "" {
		return strings.TrimSpace(answer), true
	}
	result := m
	if r, ok := m["result"].(map[string]any); ok {
		result = r
	}
	if details, ok := result["details"].(map[string]any); ok {
		if answer, ok := details["answer"].(string); ok &&
			strings.TrimSpace(answer) != "" {
			return strings.TrimSpace(answer), true
		}
	}
	if summary, ok := result["summary"].(string); ok &&
		strings.TrimSpace(summary) != "" {
		return strings.TrimSpace(summary), true
	}
	return "", false
}

// failureText is _failure_text: "couldn't do that one" plus the
// status error (on a failed chain it names the stall) or any
// answer-shaped text, flattened. python quirk kept: a detail
// that is a substring of the base line is suppressed.
func failureText(payload any) string {
	const base = "couldn't do that one"
	var detail string
	if m, ok := payload.(map[string]any); ok {
		if e, ok := m["error"].(string); ok &&
			strings.TrimSpace(e) != "" {
			detail = strings.TrimSpace(e)
		}
	}
	if detail == "" {
		detail, _ = ExtractAnswer(payload)
	}
	if detail != "" {
		flat := strings.Join(strings.Fields(detail), " ")
		if !strings.Contains(strings.ToLower(base), strings.ToLower(flat)) {
			return base + ": " + flat
		}
	}
	return base
}

// TaggedLine is tagged_line: exactly one trailing tag.
func TaggedLine(text string) string {
	return strings.TrimRightFunc(
		stripTag(strings.TrimSpace(text)), unicode.IsSpace) + Tag
}

// SplitAnswerLines is split_answer_lines: newlines are paragraph
// breaks; each paragraph is word-wrapped (long words hard-split,
// filling the current line's remainder like python textwrap) so
// every line, tag included, fits MaxAnswerLine chars. a trailing
// tag on any source line is stripped first. control characters
// are dropped (the send queue sanitizes too; belt and braces,
// since this text came from a worker result).
func SplitAnswerLines(answer string) []string {
	width := max(1, MaxAnswerLine-len(Tag))
	// python's class exactly: tab and cr survive (cr is a
	// paragraph break below, tab flattens in the wrap)
	cleaned := strings.Map(func(r rune) rune {
		if r <= 0x08 || r == 0x0b || r == 0x0c ||
			(r >= 0x0e && r <= 0x1f) || r == 0x7f {
			return -1
		}
		return r
	}, answer)
	cleaned = strings.ReplaceAll(
		strings.ReplaceAll(cleaned, "\r\n", "\n"), "\r", "\n")
	var lines []string
	for _, paragraph := range strings.Split(cleaned, "\n") {
		paragraph = strings.TrimSpace(stripTag(strings.TrimSpace(paragraph)))
		if paragraph == "" {
			continue
		}
		for _, chunk := range wrapParagraph(paragraph, width) {
			lines = append(lines, TaggedLine(chunk))
		}
	}
	return lines
}

// wrapParagraph mirrors textwrap.wrap(width, break_long_words,
// break_on_hyphens=False): internal spacing is preserved
// mid-line (whitespace flattened to spaces), a word longer than
// the width hard-splits filling the current line's remainder,
// a word that merely doesn't fit wraps whole.
func wrapParagraph(paragraph string, width int) []string {
	type token struct {
		text  string
		space bool
	}
	var tokens []token
	runes := []rune(paragraph)
	for i := 0; i < len(runes); {
		j := i
		space := unicode.IsSpace(runes[i])
		for j < len(runes) && unicode.IsSpace(runes[j]) == space {
			j++
		}
		text := string(runes[i:j])
		if space {
			text = strings.Repeat(" ", j-i)
		}
		tokens = append(tokens, token{text, space})
		i = j
	}

	var lines []string
	var cur []rune
	flush := func() {
		lines = append(lines, string(cur))
		cur = nil
	}
	for _, tok := range tokens {
		word := []rune(tok.text)
		if tok.space {
			if len(cur) == 0 {
				continue
			}
			if len(cur)+len(word) <= width {
				cur = append(cur, word...)
			} else {
				flush()
			}
			continue
		}
		for len(cur)+len(word) > width {
			if len(word) <= width {
				// fits a fresh line; wrap whole
				flush()
				break
			}
			// long word: fill this line's remainder, hard-split
			room := width - len(cur)
			if room <= 0 {
				flush()
				continue
			}
			cur = append(cur, word[:room]...)
			word = word[room:]
			flush()
		}
		cur = append(cur, word...)
	}
	if len(cur) > 0 {
		flush()
	}
	return lines
}
