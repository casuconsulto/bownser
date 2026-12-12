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


if __name__ == "__main__":
    unittest.main()
