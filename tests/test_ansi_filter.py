import unittest

from bouncer.ansi_filter import (
    classify_burst,
    is_single_line_art,
    strip_irc,
)


class TestAnsiFilter(unittest.TestCase):
    def test_strip_irc(self):
        text = "\x02Bold\x0F \x0304,01RedOnBlack\x03 \x1FUnderline\x1F"
        cleaned = strip_irc(text)
        self.assertEqual(cleaned, "Bold RedOnBlack Underline")

    def test_single_line_art(self):
        # Block characters
        self.assertTrue(is_single_line_art("████████████"))
        self.assertTrue(is_single_line_art("┌──────────┐"))

        # Dense color codes
        rainbow = "\x0304R\x0307A\x0308I\x0309N\x0312B\x0313O\x0306W"
        self.assertTrue(is_single_line_art(rainbow))

        # Repeated divider bar
        self.assertTrue(is_single_line_art("----------------------------------------"))
        self.assertTrue(is_single_line_art("========================================"))
        self.assertTrue(is_single_line_art("////////////////////////////////////////"))

        # Low alpha ASCII line
        self.assertTrue(is_single_line_art(".:*~*:._.:*~*:._.:*~*:._.:*~*:."))

        # Normal chat
        self.assertFalse(is_single_line_art("Hey what's up everyone?"))
        self.assertFalse(is_single_line_art("Check out this link: https://example.com"))

    def test_classify_burst_block_art(self):
        art_lines = [
            "██████╗  ██████╗ ██╗   ██╗███╗   ██╗███████╗",
            "██╔══██╗██╔═══██╗██║   ██║████╗  ██║██╔════╝",
            "██████╔╝██║   ██║██║   ██║██╔██╗ ██║███████╗",
            "██╔══██╗██║   ██║██║   ██║██║╚██╗██║╚════██║",
            "██████╔╝╚██████╔╝╚██████╔╝██║ ╚████║███████║",
        ]
        is_art, reason, conf = classify_burst(art_lines)
        self.assertTrue(is_art)
        self.assertIn(reason, ("block_art", "mixed_art"))
        self.assertGreaterEqual(conf, 0.8)

    def test_classify_burst_ascii_art(self):
        ascii_art = [
            "  /\\_/\\  ",
            " ( o.o ) ",
            "  > ^ <  ",
        ]
        is_art, reason, conf = classify_burst(ascii_art)
        self.assertTrue(is_art)
        self.assertEqual(reason, "ascii_art")

    def test_classify_burst_normal_chat(self):
        normal_lines = [
            "hey guys",
            "did you see that release yesterday?",
            "i was testing it out on windows and it worked great",
        ]
        is_art, reason, conf = classify_burst(normal_lines)
        self.assertFalse(is_art)
        self.assertEqual(reason, "normal_text")

    def test_classify_burst_figlet_art(self):
        # Plain-ascii figlet banner (letters/digits as ink) that
        # sailed through burst detection in #tcpdirect, dec 12 2026.
        figlet = [
            "cuuu....uK",
            "888888888",
            '8*888**"',
            "> .....",
            'Lz" ^888Nu',
            "F '8888k",
            ".. 88888>",
            "@888L 88888",
            "'8888F 8888F",
            '8F" d888"',
            '^"===* "`',
        ]
        is_art, reason, conf = classify_burst(figlet)
        self.assertTrue(is_art)
        self.assertEqual(reason, "figlet_art")

    def test_classify_burst_rapid_chat_not_figlet(self):
        chat = [
            "hey did you see the game last night",
            "yeah it was wild honestly",
            "the ending especially, unreal",
            "we should watch the next one together",
            "for sure, your place or mine",
            "mine, i will grab snacks on the way",
        ]
        is_art, reason, conf = classify_burst(chat)
        self.assertFalse(is_art)
        self.assertEqual(reason, "normal_text")

    def test_classify_burst_repeated_char_art(self):
        # tcpbot rows of g's in #tcpdirect, dec 13 2026 (oz): plain
        # repeated-character art the figlet rule missed on width
        # spread (27-wide rows next to lone g's).
        g_rows = [
            "g" * 27,
            "g" * 27,
            "g",
            "g",
            "g" * 27,
            "g" * 27,
            " g",
            " g",
            " g",
            " g",
            "g" * 27,
            "g" * 27,
        ]
        is_art, reason, conf = classify_burst(g_rows)
        self.assertTrue(is_art)
        self.assertEqual(reason, "repeated_char_art")

    def test_classify_burst_repeated_char_dotted_rows(self):
        rows = [
            "g g g g g g g g",
            "g g g g g g g g",
            "g",
            " g",
            "g g g g g g g g",
        ]
        is_art, reason, conf = classify_burst(rows)
        self.assertTrue(is_art)
        self.assertEqual(reason, "repeated_char_art")

    def test_repeated_char_negatives(self):
        # A single laugh line is not art, however long.
        is_art, _, _ = classify_burst(["g" * 27])
        self.assertFalse(is_art)
        # One repeated line inside normal chat does not swallow it.
        mixed = [
            "g" * 12,
            "lol that was great",
            "anyway what were we saying",
            "right the deploy thing",
        ]
        is_art, reason, _ = classify_burst(mixed)
        self.assertFalse(is_art)
        self.assertEqual(reason, "normal_text")
        # Tiny repeated interjections stay chat (ink floor).
        for burst in (["y"] * 4, ["ha"] * 4, ["ok"] * 5):
            is_art, _, _ = classify_burst(burst)
            self.assertFalse(is_art, burst)
        # Kaomoji rows are not the repeated-char rule's job (high
        # per-line char diversity), but bursts of them already
        # collapse via the block-char / low-alpha rules. That is
        # accepted: a kaomoji flood is art-shaped.
        is_art, _, _ = classify_burst(["(\u256f\u00b0\u25a1\u00b0)\u256f"] * 4)
        self.assertTrue(is_art)

    def test_separator_and_ellipsis_bursts_still_art(self):
        # Already caught by the single-line rules; regression guard.
        for burst in (["========"] * 4, ["...."] * 4):
            is_art, _, _ = classify_burst(burst)
            self.assertTrue(is_art, burst)


    def test_classify_burst_composite_banner_art(self):
        # tcpbot goat + "GOATMOANIN" figlet banner composite,
        # #tcpdirect dec 14 + 15 2026 (oz: "missed this one
        # somehow"). Exact lines from the shadow log. The figure
        # half is punctuation art, the banner half is letter/digit
        # ink, so every single-signal rule dilutes below threshold:
        # art lines 7/16 (rule 3 wants at least half), overall
        # alpha 0.31 (rule 4 wants under 0.25), banner lines 109
        # wide (figlet rule caps width at 80, wants uniform widths).
        goat = [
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
        ]
        is_art, reason, conf = classify_burst(goat)
        self.assertTrue(is_art)
        self.assertEqual(reason, "composite_art")
        self.assertGreaterEqual(conf, 0.8)

    def test_composite_art_negatives(self):
        # Chat burst with divider lines: art-line ratio clears the
        # composite floor, but tokens read like words.
        chat = [
            "ok so the deploy plan for tonight",
            "------------------------------",
            "first we snapshot the database",
            "then we swap the binary over",
            "------------------------------",
            "watch the logs for ten minutes",
            "if anything looks off we roll back",
            "------------------------------",
        ]
        is_art, reason, _ = classify_burst(chat)
        self.assertFalse(is_art)
        self.assertEqual(reason, "normal_text")
        # Pasted code: punctuation-dense, few wordlike tokens, but
        # no individual art lines and alpha ratio stays high.
        code = [
            "func main() {",
            "  x := compute(a, b)",
            "  if x > 10 {",
            "    log.Println(x)",
            "  }",
            "  return nil",
            "}",
            "// done",
        ]
        is_art, reason, _ = classify_burst(code)
        self.assertFalse(is_art)
        self.assertEqual(reason, "normal_text")
        # Link list: tokens are not wordlike, but lines are not
        # art lines either.
        links = [
            "check https://example.com/foo/bar",
            "and https://example.com/baz/qux",
            "also https://example.com/a/b/c",
            "https://example.com/d/e/f",
            "https://example.com/g/h/i",
            "https://example.com/j/k/l",
            "https://example.com/m/n/o",
            "https://example.com/p/q/r",
        ]
        is_art, reason, _ = classify_burst(links)
        self.assertFalse(is_art)
        self.assertEqual(reason, "normal_text")


if __name__ == "__main__":
    unittest.main()
