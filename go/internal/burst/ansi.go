// package burst is f5: burst/ansi collapsing plus the shadow art
// model, ported faithfully from bouncer/burst.py, ansi_filter.py,
// and art_model.py. rules decide; the shadow model only scores and
// logs disagreements.
package burst

import (
	"regexp"
	"strings"
	"unicode"
)

// mirc color codes: \x03[FG][,BG]
var mircColor = regexp.MustCompile("\x03(?:[0-9]{1,2}(?:,[0-9]{1,2})?)?")

// irc formatting control bytes: bold, reset, reverse, italic, underline
var mircCtrl = regexp.MustCompile("[\x02\x0f\x16\x1d\x1f]")

// non-printable control characters
var unprintable = regexp.MustCompile("[\x00-\x1f\x7f]")

// StripIRC mirrors strip_irc: mirc colors, formatting bytes, and
// unprintables removed, in that order.
func StripIRC(text string) string {
	if text == "" {
		return ""
	}
	text = mircColor.ReplaceAllString(text, "")
	text = mircCtrl.ReplaceAllString(text, "")
	text = unprintable.ReplaceAllString(text, "")
	return text
}

func isBlockChar(r rune) bool {
	// block elements + box drawing (U+2500..U+259F), geometric
	// shapes (U+25A0..U+25FF)
	return (r >= 0x2500 && r <= 0x259f) || (r >= 0x25a0 && r <= 0x25ff)
}

func countBlockChars(s string) int {
	n := 0
	for _, r := range s {
		if isBlockChar(r) {
			n++
		}
	}
	return n
}

func countColorCodes(s string) int {
	return len(mircColor.FindAllStringIndex(s, -1))
}

func countAlphaNum(s string) int {
	n := 0
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			n++
		}
	}
	return n
}

// hasRepeatedSymbol mirrors REPEATED_SYM ([^\w\s])\1{4,}: a run of
// 5+ of the same non-word non-space char. RE2 has no backrefs, so
// this is a manual scan; \w is unicode word char in python.
func hasRepeatedSymbol(s string) bool {
	var prev rune
	run := 0
	for _, r := range s {
		if r == prev {
			run++
		} else {
			prev = r
			run = 1
		}
		if run >= 5 && !isWordChar(r) && !unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func isWordChar(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// hasCharRun mirrors CHAR_RUN (.)\1{2,}: any run of 3+ same char.
func hasCharRun(s string) bool {
	var prev rune
	run := 0
	for _, r := range s {
		if r == prev {
			run++
		} else {
			prev = r
			run = 1
		}
		if run >= 3 {
			return true
		}
	}
	return false
}

// wordlike mirrors WORDLIKE ^[A-Za-z]{3,}$ plus a vowel.
func wordlike(tok string) bool {
	if len(tok) < 3 {
		return false
	}
	hasVowel := false
	for _, r := range tok {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
		switch r {
		case 'a', 'e', 'i', 'o', 'u', 'A', 'E', 'I', 'O', 'U':
			hasVowel = true
		}
	}
	return hasVowel
}

func runeLen(s string) int { return len([]rune(s)) }

// IsSingleLineArt mirrors is_single_line_art.
func IsSingleLineArt(text string) bool {
	if text == "" {
		return false
	}
	if countBlockChars(text) >= 3 {
		return true
	}
	if countColorCodes(text) >= 4 {
		return true
	}
	clean := strings.TrimSpace(StripIRC(text))
	if clean == "" {
		return false
	}
	if hasRepeatedSymbol(clean) && countAlphaNum(clean) < 4 {
		return true
	}
	if runeLen(clean) >= 10 {
		alpha := countAlphaNum(clean)
		if float64(alpha)/float64(runeLen(clean)) < 0.20 {
			return true
		}
	}
	return false
}

// ClassifyBurst mirrors classify_burst, rule order included
// (1, 2, 3, 4, 6 figlet, 7 repeated-char, 8 composite, 5 dense pair).
func ClassifyBurst(lines []string) (bool, string, float64) {
	if len(lines) == 0 {
		return false, "empty", 0.0
	}
	if len(lines) == 1 {
		art := IsSingleLineArt(lines[0])
		if art {
			return true, "single_line_art", 1.0
		}
		return false, "normal_text", 0.0
	}

	totalLines := len(lines)
	blockCount, colorCount, artLineCount, emptyLines := 0, 0, 0, 0
	totalChars, totalAlpha := 0, 0

	for _, line := range lines {
		clean := strings.TrimSpace(StripIRC(line))
		if clean == "" {
			// background-colored spaces are ink (oz dec 16
			// 22:50 cst orange bars): stripped empty but
			// color codes present -- count them, not empty.
			if countColorCodes(line) > 0 &&
				strings.TrimSpace(line) != "" {
				colorCount += countColorCodes(line)
				artLineCount++
				continue
			}
			emptyLines++
			continue
		}
		blockCount += countBlockChars(line)
		colorCount += countColorCodes(line)
		alpha := countAlphaNum(clean)
		totalChars += runeLen(clean)
		totalAlpha += alpha
		if IsSingleLineArt(line) {
			artLineCount++
		}
	}

	nonEmpty := totalLines - emptyLines
	if nonEmpty == 0 {
		return false, "all_empty", 0.0
	}

	artRatio := float64(artLineCount) / float64(nonEmpty)
	avgBlocks := float64(blockCount) / float64(nonEmpty)
	avgColors := float64(colorCount) / float64(nonEmpty)
	overallAlphaRatio := 1.0
	if totalChars > 0 {
		overallAlphaRatio = float64(totalAlpha) / float64(totalChars)
	}

	// rule 1: block drawing concentration
	if avgBlocks >= 1.5 || blockCount >= 8 {
		return true, "block_art", 0.95
	}
	// rule 2: color code concentration
	if avgColors >= 2.0 || colorCount >= 16 {
		return true, "color_art", 0.95
	}
	// rule 3: proportion of individual art lines
	if totalLines >= 3 && artRatio >= 0.50 {
		return true, "mixed_art", 0.90
	}
	// rule 4: low alphanumeric ratio
	if totalLines >= 3 && overallAlphaRatio < 0.25 {
		return true, "ascii_art", 0.85
	}

	// rule 6: figlet-shaped. letters/digits as ink, so alpha ratio
	// is high; shape gives it away: similar widths, char runs on
	// nearly every line, almost no wordlike token.
	if nonEmpty >= 5 {
		var widths []int
		runLines, tokens, wordlikeTokens := 0, 0, 0
		for _, line := range lines {
			clean := strings.TrimRightFunc(StripIRC(line), unicode.IsSpace)
			if strings.TrimSpace(clean) == "" {
				continue
			}
			widths = append(widths, runeLen(clean))
			if hasCharRun(clean) {
				runLines++
			}
			for _, tok := range strings.Fields(clean) {
				tokens++
				if wordlike(tok) {
					wordlikeTokens++
				}
			}
		}
		if len(widths) > 0 {
			maxW, minW := widths[0], widths[0]
			for _, w := range widths {
				if w > maxW {
					maxW = w
				}
				if w < minW {
					minW = w
				}
			}
			spreadCap := 6.0
			if 0.5*float64(maxW) > spreadCap {
				spreadCap = 0.5 * float64(maxW)
			}
			if maxW <= 80 &&
				float64(maxW-minW) <= spreadCap &&
				float64(runLines)/float64(nonEmpty) >= 0.6 &&
				tokens > 0 && float64(wordlikeTokens)/float64(tokens) < 0.2 {
				return true, "figlet_art", 0.85
			}
		}
	}

	// rule 7: repeated-character art. nearly every line is one char
	// repeated (spaces don't count), with real ink so tiny repeated
	// interjections stay chat.
	if nonEmpty >= 4 {
		repLines, totalInk, longestRun := 0, 0, 0
		for _, line := range lines {
			clean := strings.TrimSpace(StripIRC(line))
			if clean == "" {
				continue
			}
			var ink []rune
			for _, r := range clean {
				if !unicode.IsSpace(r) {
					ink = append(ink, r)
				}
			}
			if len(ink) == 0 {
				continue
			}
			totalInk += len(ink)
			counts := map[rune]int{}
			dominant := 0
			for _, r := range ink {
				counts[r]++
				if counts[r] > dominant {
					dominant = counts[r]
				}
			}
			if float64(dominant)/float64(len(ink)) >= 0.9 {
				repLines++
			}
			run := 1
			runes := []rune(clean)
			for i := 1; i < len(runes); i++ {
				if runes[i] == runes[i-1] {
					run++
				} else {
					run = 1
				}
				if run > longestRun {
					longestRun = run
				}
			}
		}
		if float64(repLines)/float64(nonEmpty) >= 0.8 &&
			(longestRun >= 4 || totalInk >= 20) {
			return true, "repeated_char_art", 0.85
		}
	}

	// rule 8: composite figure+banner art (oz, dec 15 2026: tcpbot
	// goat + "GOATMOANIN" figlet banner sailed through dec 14 and
	// 15). one half punctuation figure, one half letter/digit
	// banner ink, so each single-signal rule dilutes below its
	// threshold: art lines 7/16, overall alpha 0.31, banner lines
	// 109 wide. the conjunction is the signal: tall burst, solid
	// minority of individually-art lines, low overall alpha, char
	// runs everywhere, almost no wordlike token. chat with
	// dividers fails the wordlike guard; pasted code and link
	// lists fail the art-line floor. validated against the dec
	// 13-15 shadow log (575 bursts): flips exactly the two goat
	// bursts, zero model-chat bursts.
	if nonEmpty >= 6 && artRatio >= 0.35 && overallAlphaRatio < 0.45 {
		runLines, tokens, wordlikeTokens := 0, 0, 0
		for _, line := range lines {
			clean := strings.TrimRightFunc(StripIRC(line), unicode.IsSpace)
			if strings.TrimSpace(clean) == "" {
				continue
			}
			if hasCharRun(clean) {
				runLines++
			}
			for _, tok := range strings.Fields(clean) {
				tokens++
				if wordlike(tok) {
					wordlikeTokens++
				}
			}
		}
		if float64(runLines)/float64(nonEmpty) >= 0.6 &&
			tokens > 0 && float64(wordlikeTokens)/float64(tokens) < 0.10 {
			return true, "composite_art", 0.85
		}
	}

	// rule 5: 2-line burst with high art concentration
	if totalLines == 2 && (artLineCount == 2 || avgBlocks >= 2.0 || avgColors >= 4.0) {
		return true, "dense_art_pair", 0.80
	}

	return false, "normal_text", 0.0
}
