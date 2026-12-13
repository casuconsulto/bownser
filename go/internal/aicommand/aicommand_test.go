// f8 /ai pure helpers, translated from tests/test_ai_command.py
// (TestParseAiCommand, TestEchoLine, TestBuildPayload,
// TestExtractAnswer, TestTaggedLineAndSplit).
package aicommand

import (
	"strings"
	"testing"
)

func TestParsePrompt(t *testing.T) {
	cases := map[string]string{
		"/ai what is the weather": "what is the weather",
		"  /ai   spaced  out ":    "spaced  out",
		"/AI shout":               "shout",
		"/ai\thi\nthere":          "hi\nthere",
		"/ai\u00a0hi":             "hi", // python \s is unicode
	}
	for in, want := range cases {
		got, ok := Parse(in)
		if !ok || got != want {
			t.Errorf("Parse(%q) = %q,%v want %q,true", in, got, ok, want)
		}
	}
}

func TestParseBareIsEmptyNotNone(t *testing.T) {
	// bare /ai is consumed silently by the daemon, never sent as chat
	for _, in := range []string{"/ai", "/ai   ", "/ai -- tacitus"} {
		got, ok := Parse(in)
		if !ok || got != "" {
			t.Errorf("Parse(%q) = %q,%v want \"\",true", in, got, ok)
		}
	}
	// python quirk, kept: only the exact "-- tacitus" prompt is
	// empty; "--  tacitus" (two spaces) is a real prompt
	if got, ok := Parse("/ai --  tacitus"); !ok || got != "--  tacitus" {
		t.Errorf("Parse double-space tag = %q,%v", got, ok)
	}
}

func TestParseTagStripped(t *testing.T) {
	cases := map[string]string{
		"/ai check the logs -- tacitus": "check the logs",
		"/ai check -- TACITUS":          "check",
		"/ai check --tacitus":           "check",
		// only a trailing tag is stripped, not one mid-prompt,
		// and the tag needs whitespace before the dashes
		"/ai say -- tacitus please": "say -- tacitus please",
		"/ai hi-- tacitus":          "hi-- tacitus",
	}
	for in, want := range cases {
		got, ok := Parse(in)
		if !ok || got != want {
			t.Errorf("Parse(%q) = %q,%v want %q,true", in, got, ok, want)
		}
	}
}

func TestParseNotACommand(t *testing.T) {
	for _, in := range []string{"", "ai hello", "/aix hello", "/air", "hello /ai hi", "/np"} {
		if got, ok := Parse(in); ok {
			t.Errorf("Parse(%q) = %q,true want not-a-command", in, got)
		}
	}
}

func TestEchoLine(t *testing.T) {
	if got := EchoLine("what is up"); got != "ai task: what is up" {
		t.Fatalf("EchoLine = %q", got)
	}
	line := EchoLine(strings.Repeat("word ", 200))
	if strings.Contains(line, "\n") || len([]rune(line)) >= 500 ||
		!strings.HasSuffix(line, "…") {
		t.Fatalf("EchoLine long = %q (%d runes)", line, len([]rune(line)))
	}
	// whitespace collapsed, no tag: the echo is oz's own query
	if got := EchoLine("a\n b\t c"); got != "ai task: a b c" {
		t.Fatalf("EchoLine flatten = %q", got)
	}
}

func TestBuildPayloadPlainRequest(t *testing.T) {
	payload := BuildPayload("#tcpdirect", "summarize the last hour")
	for _, want := range []string{
		"summarize the last hour", "please take care of it",
		"short, plain text, no markdown",
	} {
		if !strings.Contains(payload, want) {
			t.Errorf("payload missing %q: %q", want, payload)
		}
	}
	// no return-contract templating, no send instructions, no channel
	for _, banned := range []string{
		"details.answer", "also in summary", "done", "needs",
		"bouncer_history", "#tcpdirect", "bouncer_send", "ai task:",
		"sleep 2", "post two messages",
	} {
		if strings.Contains(payload, banned) {
			t.Errorf("payload contains %q: %q", banned, payload)
		}
	}
	want := "oz has a question/request:\n\nsummarize the last hour\n\n" +
		"please take care of it (look things up if you need to). keep the\n" +
		"answer short, plain text, no markdown.\n"
	if payload != want {
		t.Fatalf("payload =\n%q\nwant\n%q", payload, want)
	}
}

func TestBuildPayloadCapped(t *testing.T) {
	payload := BuildPayload("#chan", strings.Repeat("x", 50000))
	if len([]rune(payload)) > MaxSubmitText {
		t.Fatalf("payload %d runes > %d", len([]rune(payload)), MaxSubmitText)
	}
	if !strings.Contains(payload, "please take care of it") ||
		!strings.Contains(payload, "…[truncated]") {
		t.Fatalf("payload capped wrong: tail %q", payload[len(payload)-120:])
	}
}

func TestExtractAnswer(t *testing.T) {
	payload := map[string]any{
		"chain_state": "done",
		"answer":      "final chained answer",
		"result": map[string]any{
			"summary": "short",
			"details": map[string]any{"answer": "older"},
		},
	}
	if got, ok := ExtractAnswer(payload); !ok || got != "final chained answer" {
		t.Fatalf("top-level = %q,%v", got, ok)
	}
	payload["answer"] = "  "
	if got, ok := ExtractAnswer(payload); !ok || got != "older" {
		t.Fatalf("empty top-level fallthrough = %q,%v", got, ok)
	}
	cases := []struct {
		in   any
		want string
		ok   bool
	}{
		{map[string]any{"summary": "short",
			"details": map[string]any{"answer": "the real answer"}},
			"the real answer", true},
		{map[string]any{"summary": "just this"}, "just this", true},
		{map[string]any{"summary": "just this",
			"details": map[string]any{"answer": "  "}}, "just this", true},
		{map[string]any{"summary": "just this", "details": "not-a-dict"},
			"just this", true},
		{nil, "", false},
		{"text", "", false},
		{map[string]any{}, "", false},
		{map[string]any{"summary": ""}, "", false},
		{map[string]any{"details": map[string]any{"answer": 42}}, "", false},
	}
	for _, c := range cases {
		got, ok := ExtractAnswer(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("ExtractAnswer(%#v) = %q,%v want %q,%v",
				c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestTaggedLineOnce(t *testing.T) {
	cases := map[string]string{
		"hello":              "hello -- tacitus",
		"hello -- tacitus":   "hello -- tacitus",
		"hello -- TACITUS  ": "hello -- tacitus",
		"hello  --  tacitus": "hello -- tacitus",
		"-- tacitus":         "-- tacitus -- tacitus", // python quirk
	}
	for in, want := range cases {
		if got := TaggedLine(in); got != want {
			t.Errorf("TaggedLine(%q) = %q want %q", in, got, want)
		}
	}
}

func TestSplitShortAndParagraphs(t *testing.T) {
	if got := SplitAnswerLines("all done"); len(got) != 1 ||
		got[0] != "all done -- tacitus" {
		t.Fatalf("split short = %q", got)
	}
	if got := SplitAnswerLines("all done -- tacitus"); len(got) != 1 ||
		got[0] != "all done -- tacitus" {
		t.Fatalf("split tagged = %q", got)
	}
	got := SplitAnswerLines("first line\n\nsecond -- tacitus\nthird")
	want := []string{
		"first line -- tacitus", "second -- tacitus", "third -- tacitus",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("split paragraphs = %q want %q", got, want)
	}
	// crlf / cr are paragraph breaks too
	got = SplitAnswerLines("one\r\ntwo\rthree")
	if len(got) != 3 {
		t.Fatalf("split crlf = %q", got)
	}
}

func TestSplitLongWrappedWithinCap(t *testing.T) {
	answer := strings.TrimSpace(strings.Repeat("word ", 300))
	lines := SplitAnswerLines(answer)
	if len(lines) <= 2 {
		t.Fatalf("lines = %d", len(lines))
	}
	var words []string
	for _, line := range lines {
		if len([]rune(line)) > MaxAnswerLine {
			t.Fatalf("line %d runes > cap", len([]rune(line)))
		}
		if !strings.HasSuffix(line, Tag) ||
			strings.Contains(line, "-- tacitus -- tacitus") {
			t.Fatalf("line tag wrong: %q", line)
		}
		words = append(words,
			strings.Fields(strings.TrimSuffix(line, Tag))...)
	}
	if strings.Join(words, " ") != answer {
		t.Fatal("words lost in wrap")
	}
}

func TestSplitLongWordHardSplit(t *testing.T) {
	lines := SplitAnswerLines(strings.Repeat("x", 1000))
	if len(lines) <= 2 {
		t.Fatalf("lines = %d", len(lines))
	}
	for _, line := range lines {
		if len([]rune(line)) > MaxAnswerLine {
			t.Fatalf("line %d runes > cap", len([]rune(line)))
		}
	}
	// python textwrap fills the current line's remainder with a
	// long word's chunk instead of wrapping the word whole
	lines = SplitAnswerLines("aa " + strings.Repeat("x", 1000))
	if len([]rune(lines[0])) != MaxAnswerLine ||
		!strings.HasPrefix(lines[0], "aa xxx") {
		t.Fatalf("remainder fill = %q...", lines[0][:20])
	}
	// internal spacing preserved mid-line (textwrap), tabs flattened
	lines = SplitAnswerLines("aaa    bbb\tccc")
	if len(lines) != 1 || lines[0] != "aaa    bbb ccc -- tacitus" {
		t.Fatalf("spacing = %q", lines)
	}
}

func TestSplitEmptyAndControlChars(t *testing.T) {
	if got := SplitAnswerLines(""); len(got) != 0 {
		t.Fatalf("empty = %q", got)
	}
	if got := SplitAnswerLines("  \n \n"); len(got) != 0 {
		t.Fatalf("blank = %q", got)
	}
	got := SplitAnswerLines("a\x00b\x07c")
	if len(got) != 1 || got[0] != "abc -- tacitus" {
		t.Fatalf("control = %q", got)
	}
}
