"""
ANSI and ASCII art heuristic detection, sanitization, and burst classification.
Ports the robust classification rules from extendobot/classes/AnsiFilter.rb.
"""

import re
from typing import List, Tuple

# Unicode Block Elements (U+2580..U+259F), Box Drawing (U+2500..U+257F),
# and Geometric Shapes (U+25A0..U+25FF).
BLOCK_CHARS = re.compile(r"[\u2500-\u259F\u25A0-\u25FF]")

# mIRC color codes: \x03[FG][,BG]
MIRC_COLOR = re.compile(r"\x03(?:\d{1,2}(?:,\d{1,2})?)?")

# IRC formatting control bytes: bold (\x02), reset (\x0F), reverse (\x16), italic (\x1D), underline (\x1F)
MIRC_CTRL = re.compile(r"[\x02\x0F\x16\x1D\x1F]")

# Repeated punctuation / drawing symbols (e.g. "----------", "======", "//////", ".......")
REPEATED_SYM = re.compile(r"([^\w\s])\1{4,}")

# Any run of the same character (figlet ink: "888", "uuu", "===")
CHAR_RUN = re.compile(r"(.)\1{2,}")

# A token that reads like a word: letters only, with a vowel
WORDLIKE = re.compile(r"^[A-Za-z]{3,}$")
VOWEL = re.compile(r"[aeiouAEIOU]")

# Non-printable control characters
UNPRINTABLE = re.compile(r"[\x00-\x1F\x7F]")


def strip_irc(text: str) -> str:
    """Strip mIRC color codes, formatting control bytes, and unprintable characters."""
    if not text:
        return ""
    text = MIRC_COLOR.sub("", text)
    text = MIRC_CTRL.sub("", text)
    text = UNPRINTABLE.sub("", text)
    return text


def is_single_line_art(text: str) -> bool:
    """
    Check if a single line constitutes an ANSI art line, divider bar,
    or high-density formatting dump.
    """
    if not text:
        return False

    # 1. Block character density
    block_count = len(BLOCK_CHARS.findall(text))
    if block_count >= 3:
        return True

    # 2. Dense mIRC color codes
    color_count = len(MIRC_COLOR.findall(text))
    if color_count >= 4:
        return True

    clean = strip_irc(text).strip()
    if not clean:
        return False

    # 3. Repeated symbol divider lines (e.g. "────────", "==========", "----------")
    if REPEATED_SYM.search(clean):
        alpha_count = len(re.findall(r"[a-zA-Z0-9]", clean))
        if alpha_count < 4:
            return True

    # 4. Low alphanumeric density on lines of non-trivial length (>= 10 chars)
    if len(clean) >= 10:
        alpha = len(re.findall(r"[a-zA-Z0-9]", clean))
        if (alpha / len(clean)) < 0.20:
            return True

    return False


def classify_burst(lines: List[str]) -> Tuple[bool, str, float]:
    """
    Evaluate whether a sequence of lines (a rapid burst from the same user)
    constitutes an ANSI/ASCII art block.

    Returns:
        (is_art, reason, confidence)
    """
    if not lines:
        return (False, "empty", 0.0)

    if len(lines) == 1:
        art = is_single_line_art(lines[0])
        return (art, "single_line_art" if art else "normal_text", 1.0 if art else 0.0)

    total_lines = len(lines)
    block_count = 0
    color_count = 0
    art_line_count = 0
    empty_lines = 0
    total_chars = 0
    total_alpha = 0

    for line in lines:
        s = str(line)
        clean = strip_irc(s).strip()
        if not clean:
            empty_lines += 1
            continue

        blocks = len(BLOCK_CHARS.findall(s))
        colors = len(MIRC_COLOR.findall(s))
        block_count += blocks
        color_count += colors

        alpha = len(re.findall(r"[a-zA-Z0-9]", clean))
        total_chars += len(clean)
        total_alpha += alpha

        if is_single_line_art(s):
            art_line_count += 1

    non_empty = total_lines - empty_lines
    if non_empty == 0:
        return (False, "all_empty", 0.0)

    art_ratio = art_line_count / non_empty
    avg_blocks = block_count / non_empty
    avg_colors = color_count / non_empty
    overall_alpha_ratio = (total_alpha / total_chars) if total_chars > 0 else 1.0

    # Rule 1: High block drawing character concentration (ANSI/Unicode block art)
    if avg_blocks >= 1.5 or block_count >= 8:
        return (True, "block_art", 0.95)

    # Rule 2: High color code concentration (e.g. rainbow art floods)
    if avg_colors >= 2.0 or color_count >= 16:
        return (True, "color_art", 0.95)

    # Rule 3: Significant proportion of individual art lines in a multi-line burst
    if total_lines >= 3 and art_ratio >= 0.50:
        return (True, "mixed_art", 0.90)

    # Rule 4: Low overall alphanumeric ratio (ASCII art figures/diagrams)
    if total_lines >= 3 and overall_alpha_ratio < 0.25:
        return (True, "ascii_art", 0.85)

    # Rule 6: Figlet-shaped burst. Figlet/toilet fonts draw with
    # letters and digits as ink, so alphanumeric ratio is high and
    # rules 1-4 all miss (oz, dec 12 2026: a plain-ascii banner
    # sailed straight through). The shape gives it away instead:
    # many lines of similar width, nearly every line carrying a
    # character run, and almost no token that reads like a word.
    if non_empty >= 5:
        widths = []
        run_lines = 0
        tokens = 0
        wordlike = 0
        for line in lines:
            clean = strip_irc(str(line)).rstrip()
            if not clean.strip():
                continue
            widths.append(len(clean))
            if CHAR_RUN.search(clean):
                run_lines += 1
            for tok in clean.split():
                tokens += 1
                if WORDLIKE.match(tok) and VOWEL.search(tok):
                    wordlike += 1
        if (widths and max(widths) <= 80
                and (max(widths) - min(widths))
                    <= max(6, 0.5 * max(widths))
                and run_lines / non_empty >= 0.6
                and tokens > 0 and wordlike / tokens < 0.2):
            return (True, "figlet_art", 0.85)

    # Rule 7: Repeated-character art (oz, dec 13 2026: tcpbot rows
    # of g's sailed through). Plain-ascii art drawn with one repeated
    # character: nearly every line is a single character repeated,
    # spaces not counting (27 g's, a lone g, space+g, dotted rows).
    # The figlet rule misses it when widths vary wildly (27 vs 1),
    # and single-line rules only treat repeated *symbols* as art,
    # never repeated letters. Guards against swallowing chat: burst
    # of >=4 non-empty lines, >=80% of them repetition-shaped
    # (dominant char >=90% of the line's non-space chars), and real
    # ink (a run of >=4 somewhere, or >=20 non-space chars total)
    # so tiny repeated interjections ("y" x4, "ha" x4) stay chat.
    # A single repeated-char line is never art on its own. Kaomoji
    # rows are not this rule's job (high per-line diversity); bursts
    # of them already collapse via the block/low-alpha rules.
    if non_empty >= 4:
        rep_lines = 0
        total_ink = 0
        longest_run = 0
        for line in lines:
            clean = strip_irc(str(line)).strip()
            if not clean:
                continue
            ink = [c for c in clean if not c.isspace()]
            if not ink:
                continue
            total_ink += len(ink)
            counts: dict = {}
            for c in ink:
                counts[c] = counts.get(c, 0) + 1
            if max(counts.values()) / len(ink) >= 0.9:
                rep_lines += 1
            run = 1
            for a, b in zip(clean, clean[1:]):
                run = run + 1 if a == b else 1
                if run > longest_run:
                    longest_run = run
        if (rep_lines / non_empty >= 0.8
                and (longest_run >= 4 or total_ink >= 20)):
            return (True, "repeated_char_art", 0.85)

    # Rule 8: Composite figure+banner art (oz, dec 15 2026: tcpbot
    # goat + "GOATMOANIN" figlet banner sailed through dec 14 and
    # 15). One half punctuation figure, one half letter/digit
    # banner ink, so each single-signal rule dilutes below its
    # threshold: art lines 7/16 (rule 3 wants >=50%), overall
    # alpha 0.31 (rule 4 wants <0.25), banner lines 109 wide
    # (figlet rule caps width at 80 and wants uniform widths).
    # The conjunction is the signal: a tall burst where a solid
    # minority of lines are individually art, overall alpha stays
    # low, char runs are everywhere, and almost no token reads
    # like a word. Chat with dividers fails the wordlike guard;
    # pasted code and link lists fail the art-line floor.
    # Validated against the dec 13-15 shadow log (575 bursts):
    # flips exactly the two goat bursts, zero model-chat bursts.
    if non_empty >= 6 and art_ratio >= 0.35 and overall_alpha_ratio < 0.45:
        run_lines = 0
        tokens = 0
        wordlike = 0
        for line in lines:
            clean = strip_irc(str(line)).rstrip()
            if not clean.strip():
                continue
            if CHAR_RUN.search(clean):
                run_lines += 1
            for tok in clean.split():
                tokens += 1
                if WORDLIKE.match(tok) and VOWEL.search(tok):
                    wordlike += 1
        if (run_lines / non_empty >= 0.6
                and tokens > 0 and wordlike / tokens < 0.10):
            return (True, "composite_art", 0.85)

    # Rule 5: 2-line burst with high art concentration
    if total_lines == 2 and (art_line_count == 2 or avg_blocks >= 2.0 or avg_colors >= 4.0):
        return (True, "dense_art_pair", 0.80)

    return (False, "normal_text", 0.0)
