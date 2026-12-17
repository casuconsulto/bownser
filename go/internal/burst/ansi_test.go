// f5 intake translated from tests/test_ansi_filter.py (box source
// wins where they disagree; they don't here).
package burst

import "testing"

func TestStripIRC(t *testing.T) {
	text := "\x02Bold\x0f \x0304,01RedOnBlack\x03 \x1fUnderline\x1f"
	if got := StripIRC(text); got != "Bold RedOnBlack Underline" {
		t.Fatalf("StripIRC = %q", got)
	}
	if got := StripIRC(""); got != "" {
		t.Fatalf("StripIRC empty = %q", got)
	}
}

func TestSingleLineArt(t *testing.T) {
	art := []string{
		"████████████",
		"┌──────────┐",
		"\x0304R\x0307A\x0308I\x0309N\x0312B\x0313O\x0306W",
		"----------------------------------------",
		"========================================",
		"////////////////////////////////////////",
		".:*~*:._.:*~*:._.:*~*:._.:*~*:.",
	}
	for _, line := range art {
		if !IsSingleLineArt(line) {
			t.Errorf("IsSingleLineArt(%q) = false, want true", line)
		}
	}
	chat := []string{
		"Hey what's up everyone?",
		"Check out this link: https://example.com",
		"",
	}
	for _, line := range chat {
		if IsSingleLineArt(line) {
			t.Errorf("IsSingleLineArt(%q) = true, want false", line)
		}
	}
}

func TestClassifyBurstBlockArt(t *testing.T) {
	lines := []string{
		"██████╗  ██████╗ ██╗   ██╗███╗   ██╗███████╗",
		"██╔══██╗██╔═══██╗██║   ██║████╗  ██║██╔════╝",
		"██████╔╝██║   ██║██║   ██║██║╚██╗██║╚════██║",
		"██╔══██╗██║   ██║██║   ██║██║╚██╗██║╚════██║",
		"██████╔╝╚██████╔╝╚██████╔╝██║ ╚████║███████║",
	}
	isArt, reason, conf := ClassifyBurst(lines)
	if !isArt || (reason != "block_art" && reason != "mixed_art") || conf < 0.8 {
		t.Fatalf("ClassifyBurst = %v %q %v", isArt, reason, conf)
	}
}

func TestClassifyBurstASCIIArt(t *testing.T) {
	isArt, reason, _ := ClassifyBurst([]string{"  /\\_/\\  ", " ( o.o ) ", "  > ^ <  "})
	if !isArt || reason != "ascii_art" {
		t.Fatalf("ClassifyBurst = %v %q", isArt, reason)
	}
}

func TestClassifyBurstNormalChat(t *testing.T) {
	isArt, reason, _ := ClassifyBurst([]string{
		"hey guys",
		"did you see that release yesterday?",
		"i was testing it out on windows and it worked great",
	})
	if isArt || reason != "normal_text" {
		t.Fatalf("ClassifyBurst = %v %q", isArt, reason)
	}
}

func TestClassifyBurstFigletArt(t *testing.T) {
	figlet := []string{
		"cuuu....uK", "888888888", `8*888**"`, "> .....", `Lz" ^888Nu`,
		"F '8888k", ".. 88888>", "@888L 88888", "'8888F 8888F",
		`8F" d888"`, `^"===* "` + "`",
	}
	isArt, reason, _ := ClassifyBurst(figlet)
	if !isArt || reason != "figlet_art" {
		t.Fatalf("ClassifyBurst = %v %q", isArt, reason)
	}
}

func TestClassifyBurstRapidChatNotFiglet(t *testing.T) {
	isArt, reason, _ := ClassifyBurst([]string{
		"hey did you see the game last night",
		"yeah it was wild honestly",
		"the ending especially, unreal",
		"we should watch the next one together",
		"for sure, your place or mine",
		"mine, i will grab snacks on the way",
	})
	if isArt || reason != "normal_text" {
		t.Fatalf("ClassifyBurst = %v %q", isArt, reason)
	}
}

func gRows() []string {
	g27 := "ggggggggggggggggggggggggggg"
	return []string{g27, g27, "g", "g", g27, g27, " g", " g", " g", " g", g27, g27}
}

func TestClassifyBurstRepeatedCharArt(t *testing.T) {
	isArt, reason, _ := ClassifyBurst(gRows())
	if !isArt || reason != "repeated_char_art" {
		t.Fatalf("ClassifyBurst = %v %q", isArt, reason)
	}
	isArt, reason, _ = ClassifyBurst([]string{
		"g g g g g g g g", "g g g g g g g g", "g", " g", "g g g g g g g g",
	})
	if !isArt || reason != "repeated_char_art" {
		t.Fatalf("dotted ClassifyBurst = %v %q", isArt, reason)
	}
}

func TestRepeatedCharNegatives(t *testing.T) {
	if isArt, _, _ := ClassifyBurst([]string{"ggggggggggggggggggggggggggg"}); isArt {
		t.Fatal("single repeated line classified art")
	}
	isArt, reason, _ := ClassifyBurst([]string{
		"gggggggggggg", "lol that was great",
		"anyway what were we saying", "right the deploy thing",
	})
	if isArt || reason != "normal_text" {
		t.Fatalf("mixed = %v %q", isArt, reason)
	}
	for _, burst := range [][]string{
		{"y", "y", "y", "y"},
		{"ha", "ha", "ha", "ha"},
		{"ok", "ok", "ok", "ok", "ok"},
	} {
		if isArt, _, _ := ClassifyBurst(burst); isArt {
			t.Fatalf("tiny interjections %v classified art", burst)
		}
	}
	kaomoji := "(╯°□°)╯"
	if isArt, _, _ := ClassifyBurst([]string{kaomoji, kaomoji, kaomoji, kaomoji}); !isArt {
		t.Fatal("kaomoji flood not art (block/low-alpha rules should catch)")
	}
}

func TestSeparatorAndEllipsisBurstsStillArt(t *testing.T) {
	for _, burst := range [][]string{
		{"========", "========", "========", "========"},
		{"....", "....", "....", "...."},
	} {
		if isArt, _, _ := ClassifyBurst(burst); !isArt {
			t.Fatalf("%v not art", burst)
		}
	}
}

func TestClassifyEmptyAndAllEmpty(t *testing.T) {
	if isArt, reason, conf := ClassifyBurst(nil); isArt || reason != "empty" || conf != 0 {
		t.Fatalf("empty = %v %q %v", isArt, reason, conf)
	}
	if isArt, reason, _ := ClassifyBurst([]string{"", "  ", ""}); isArt || reason != "all_empty" {
		t.Fatalf("all_empty = %v %q", isArt, reason)
	}
	if isArt, reason, conf := ClassifyBurst([]string{"████"}); !isArt || reason != "single_line_art" || conf != 1.0 {
		t.Fatalf("single art = %v %q %v", isArt, reason, conf)
	}
}

// tcpbot goat + "GOATMOANIN" figlet banner composite, #tcpdirect
// dec 14 + 15 2026 (oz: "missed this one somehow"). exact lines
// from the shadow log. figure half punctuation art, banner half
// letter/digit ink: art lines 7/16, overall alpha 0.31, banner
// lines 109 wide, so rules 3/4/6 all dilute below threshold.
func TestClassifyBurstCompositeBannerArt(t *testing.T) {
	goat := []string{
		"      ___.       _________________\u000f",
		"     //  \\\\     / MMMMMMMMMMMMMM /\u000f",
		"    ((   ''    / _______________/\u000f",
		"     \\\\__,    /_/  *violiently*\u000f",
		"    /6 (%)\\,\u000f",
		"   (__/:\";,;\\--____----_\u000f",
		"    ;; :';,:';`;,';,;';`,`_\u000f",
		"      ;:,;;';';,;':,';';,-5\\\u000f",
		"       ;,;,;';';,;':;';'; 5/\u000f",
		"       / ;,';';,;';,;';;'\u000f",
		"      / / |';/~~~~~\\';;'   dP\"\"b8  dP\"Yb     db    888888     8b    d8  dP\"Yb     db    88b 88 88 88b 88  .o.\u000f",
		"     ( 5  | |      || |   dP   `\" dP   Yb   dPYb     88       88b  d88 dP   Yb   dPYb   88Yb88 88 88Yb88 ,dP'\u000f",
		"      \\_\\ | |      || |   Yb  \"88 Yb   dP  dP__Yb    88       88YbdP88 Yb   dP  dP__Yb  88 Y88 88 88 Y88\u000f",
		"       \\5 | |      || |    YboodP  YbodP  dP\"\"\"\"Yb   88       88 YY 88  YbodP  dP\"\"\"\"Yb 88  Y8 88 88  Y8\u000f",
		"          5_|      55_|\u000f",
		"          55/      555/\u000f",
	}
	isArt, reason, conf := ClassifyBurst(goat)
	if !isArt || reason != "composite_art" || conf < 0.8 {
		t.Fatalf("ClassifyBurst = %v %q %v", isArt, reason, conf)
	}
}

func TestCompositeArtNegatives(t *testing.T) {
	// chat with dividers: art-line ratio clears the floor, but
	// tokens read like words.
	chat := []string{
		"ok so the deploy plan for tonight",
		"------------------------------",
		"first we snapshot the database",
		"then we swap the binary over",
		"------------------------------",
		"watch the logs for ten minutes",
		"if anything looks off we roll back",
		"------------------------------",
	}
	if isArt, reason, _ := ClassifyBurst(chat); isArt || reason != "normal_text" {
		t.Fatalf("chat ClassifyBurst = %v %q", isArt, reason)
	}
	// pasted code: punctuation-dense, few wordlike tokens, but no
	// individual art lines and alpha ratio stays high.
	code := []string{
		"func main() {",
		"  x := compute(a, b)",
		"  if x > 10 {",
		"    log.Println(x)",
		"  }",
		"  return nil",
		"}",
		"// done",
	}
	if isArt, reason, _ := ClassifyBurst(code); isArt || reason != "normal_text" {
		t.Fatalf("code ClassifyBurst = %v %q", isArt, reason)
	}
	// link list: tokens not wordlike, lines not art lines.
	links := []string{
		"check https://example.com/foo/bar",
		"and https://example.com/baz/qux",
		"also https://example.com/a/b/c",
		"https://example.com/d/e/f",
		"https://example.com/g/h/i",
		"https://example.com/j/k/l",
		"https://example.com/m/n/o",
		"https://example.com/p/q/r",
	}
	if isArt, reason, _ := ClassifyBurst(links); isArt || reason != "normal_text" {
		t.Fatalf("links ClassifyBurst = %v %q", isArt, reason)
	}
}

// oz dec 16 22:50 cst: orange bg-colored-space bars
// stripped to empty, classified all_empty, raw expanded.
func TestClassifyBurstBgColoredSpaces(t *testing.T) {
	lines := []string{
		"\x0307,07    \x0f", " \x0307,07        \x0f",
		"  \x0307,07            \x0f", "   \x0307,07        \x0f",
		"    \x0307,07    \x0f", "     \x0307,07  \x0f",
	}
	isArt, reason, _ := ClassifyBurst(lines)
	if !isArt {
		t.Fatalf("ClassifyBurst = %v %q, want art", isArt, reason)
	}
}
