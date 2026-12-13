package burst

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// FeatureNames is part of the weights-file contract: append and
// retrain, never reorder in place. mirrors art_model.FEATURE_NAMES.
var FeatureNames = []string{
	"line_count_log",
	"nonempty_ratio",
	"width_mean_log",
	"width_max_log",
	"width_cv",
	"width_range_ratio",
	"total_chars_log",
	"alpha_ratio",
	"digit_ratio",
	"space_ratio",
	"symbol_ratio",
	"block_ratio",
	"box_ratio",
	"other_ratio",
	"dominant_char_ratio",
	"mean_line_dominant_ratio",
	"repetition_line_ratio",
	"repeated_char_ink_ratio",
	"repetition_width_cv",
	"entropy_bits",
	"unique_char_ratio",
	"color_codes_per_line_log",
	"formatting_codes_per_line_log",
	"run_char_fraction",
	"run_line_ratio",
	"max_run_log",
	"wordlike_token_ratio",
	"tokens_per_line_log",
	"avg_token_len_log",
	"leading_space_ratio",
	"leading_space_line_ratio",
	"empty_ratio",
}

// embedded copy of bouncer/art_model_weights.json (python loads it
// beside the module; the static go binary embeds it). a test pins
// the two files byte-identical so retraining can't drift silently.
//
//go:embed art_model_weights.json
var embeddedWeights []byte

func safeDiv(num, den float64) float64 {
	if den == 0 {
		return 0
	}
	return num / den
}

// ExtractFeatures mirrors art_model.extract_features. lengths are
// rune counts, as python len() counts code points.
func ExtractFeatures(lines []string) map[string]float64 {
	totalLines := len(lines)
	cleanLines := make([]string, totalLines)
	for i, line := range lines {
		cleanLines[i] = strings.TrimRight(StripIRC(line), "\r\n")
	}
	var nonempty []string
	for _, line := range cleanLines {
		if strings.TrimSpace(line) != "" {
			nonempty = append(nonempty, line)
		}
	}
	nonemptyCount := len(nonempty)

	widths := make([]int, len(nonempty))
	for i, line := range nonempty {
		widths[i] = runeLen(line)
	}
	widthSum := 0
	widthMax, widthMin := 0, 0
	for i, w := range widths {
		widthSum += w
		if i == 0 || w > widthMax {
			widthMax = w
		}
		if i == 0 || w < widthMin {
			widthMin = w
		}
	}
	widthMean := safeDiv(float64(widthSum), float64(len(widths)))
	widthVarSum := 0.0
	for _, w := range widths {
		d := float64(w) - widthMean
		widthVarSum += d * d
	}
	widthVar := safeDiv(widthVarSum, float64(len(widths)))
	widthStd := math.Sqrt(widthVar)

	joined := strings.Join(cleanLines, "\n")
	totalChars := runeLen(joined)
	var nonspace []rune
	alpha, digit, spaces, block, box, symbol := 0, 0, 0, 0, 0, 0
	for _, r := range joined {
		if !unicode.IsSpace(r) {
			nonspace = append(nonspace, r)
		}
		switch {
		case r < 128 && unicode.IsLetter(r):
			alpha++
		case r < 128 && unicode.IsDigit(r):
			digit++
		}
		if unicode.IsSpace(r) {
			spaces++
		}
		if r >= 0x2580 && r <= 0x259f || r >= 0x25a0 && r <= 0x25ff {
			block++
		}
		if r >= 0x2500 && r <= 0x257f {
			box++
		}
		if r < 128 && !isAlphaNumASCII(r) && !unicode.IsSpace(r) {
			symbol++
		}
	}
	nonspaceCount := len(nonspace)
	other := totalChars - alpha - digit - spaces - block - box - symbol
	if other < 0 {
		other = 0
	}

	counts := map[rune]int{}
	dominant := 0
	for _, r := range nonspace {
		counts[r]++
		if counts[r] > dominant {
			dominant = counts[r]
		}
	}
	entropy := 0.0
	if nonspaceCount > 0 {
		for _, count := range counts {
			p := float64(count) / float64(nonspaceCount)
			entropy -= p * math.Log2(p)
		}
	}

	var lineDominantRatios []float64
	repetitionLines, repetitionInk := 0, 0
	runLines, runChars, maxRun := 0, 0, 0
	leadingSpaceChars := 0
	tokens, wordlikeTokens, tokenChars := 0, 0, 0

	for _, line := range nonempty {
		var ink []rune
		for _, r := range line {
			if !unicode.IsSpace(r) {
				ink = append(ink, r)
			}
		}
		if len(ink) > 0 {
			lineCounts := map[rune]int{}
			lineDominant := 0
			for _, r := range ink {
				lineCounts[r]++
				if lineCounts[r] > lineDominant {
					lineDominant = lineCounts[r]
				}
			}
			ratio := float64(lineDominant) / float64(len(ink))
			lineDominantRatios = append(lineDominantRatios, ratio)
			if ratio >= 0.9 {
				repetitionLines++
				repetitionInk += len(ink)
			}
		}
		if hasCharRun(line) {
			runLines++
		}
		runes := []rune(line)
		run := 1
		for i := 1; i < len(runes); i++ {
			prev, cur := runes[i-1], runes[i]
			if cur == prev {
				run++
			} else {
				if run >= 3 && !unicode.IsSpace(prev) {
					runChars += run
				}
				if run > maxRun {
					maxRun = run
				}
				run = 1
			}
		}
		if len(runes) > 0 {
			if run >= 3 && !unicode.IsSpace(runes[len(runes)-1]) {
				runChars += run
			}
			if run > maxRun {
				maxRun = run
			}
		}
		leadingSpaceChars += runeLen(line) - runeLen(strings.TrimLeft(line, " "))
		for _, tok := range strings.Fields(line) {
			tokens++
			tokenChars += runeLen(tok)
			if wordlike(tok) {
				wordlikeTokens++
			}
		}
	}

	colorCodes, ctrlCodes := 0, 0
	for _, line := range lines {
		colorCodes += countColorCodes(line)
		ctrlCodes += len(mircCtrl.FindAllStringIndex(line, -1))
	}
	leadingSpaceLines := 0
	for _, line := range nonempty {
		if strings.HasPrefix(line, " ") {
			leadingSpaceLines++
		}
	}

	lineDominantSum := 0.0
	for _, r := range lineDominantRatios {
		lineDominantSum += r
	}
	maxTotal := totalLines
	if maxTotal < 1 {
		maxTotal = 1
	}
	maxNonempty := nonemptyCount
	if maxNonempty < 1 {
		maxNonempty = 1
	}
	widthCV := safeDiv(widthStd, widthMean+1.0)
	repetitionRatio := safeDiv(float64(repetitionLines), float64(nonemptyCount))

	return map[string]float64{
		"line_count_log":                math.Log1p(float64(totalLines)),
		"nonempty_ratio":                safeDiv(float64(nonemptyCount), float64(totalLines)),
		"width_mean_log":                math.Log1p(widthMean),
		"width_max_log":                 math.Log1p(float64(widthMax)),
		"width_cv":                      widthCV,
		"width_range_ratio":             safeDiv(float64(widthMax-widthMin), float64(widthMax)+1.0),
		"total_chars_log":               math.Log1p(float64(totalChars)),
		"alpha_ratio":                   safeDiv(float64(alpha), float64(totalChars)),
		"digit_ratio":                   safeDiv(float64(digit), float64(totalChars)),
		"space_ratio":                   safeDiv(float64(spaces), float64(totalChars)),
		"symbol_ratio":                  safeDiv(float64(symbol), float64(totalChars)),
		"block_ratio":                   safeDiv(float64(block), float64(totalChars)),
		"box_ratio":                     safeDiv(float64(box), float64(totalChars)),
		"other_ratio":                   safeDiv(float64(other), float64(totalChars)),
		"dominant_char_ratio":           safeDiv(float64(dominant), float64(nonspaceCount)),
		"mean_line_dominant_ratio":      safeDiv(lineDominantSum, float64(len(lineDominantRatios))),
		"repetition_line_ratio":         repetitionRatio,
		"repeated_char_ink_ratio":       safeDiv(float64(repetitionInk), float64(nonspaceCount)),
		"repetition_width_cv":           repetitionRatio * widthCV,
		"entropy_bits":                  entropy,
		"unique_char_ratio":             safeDiv(float64(len(counts)), math.Sqrt(float64(nonspaceCount))+1.0),
		"color_codes_per_line_log":      math.Log1p(safeDiv(float64(colorCodes), float64(maxTotal))),
		"formatting_codes_per_line_log": math.Log1p(safeDiv(float64(colorCodes+ctrlCodes), float64(maxTotal))),
		"run_char_fraction":             safeDiv(float64(runChars), float64(nonspaceCount)),
		"run_line_ratio":                safeDiv(float64(runLines), float64(nonemptyCount)),
		"max_run_log":                   math.Log1p(float64(maxRun)),
		"wordlike_token_ratio":          safeDiv(float64(wordlikeTokens), float64(tokens)),
		"tokens_per_line_log":           math.Log1p(safeDiv(float64(tokens), float64(maxNonempty))),
		"avg_token_len_log":             math.Log1p(safeDiv(float64(tokenChars), float64(tokens))),
		"leading_space_ratio":           safeDiv(float64(leadingSpaceChars), float64(totalChars)),
		"leading_space_line_ratio":      safeDiv(float64(leadingSpaceLines), float64(nonemptyCount)),
		"empty_ratio":                   safeDiv(float64(totalLines-nonemptyCount), float64(totalLines)),
	}
}

func isAlphaNumASCII(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// ArtModel is logistic regression over FeatureNames.
type ArtModel struct {
	Threshold float64
	Intercept float64
	Means     []float64
	Scales    []float64
	Weights   []float64
	Metadata  map[string]any
}

type weightsFile struct {
	Threshold    float64        `json:"threshold"`
	Intercept    float64        `json:"intercept"`
	FeatureNames []string       `json:"feature_names"`
	Means        []float64      `json:"means"`
	Scales       []float64      `json:"scales"`
	Weights      []float64      `json:"weights"`
	Metadata     map[string]any `json:"metadata"`
}

func modelFromWeights(w weightsFile) (*ArtModel, error) {
	if len(w.FeatureNames) != len(FeatureNames) {
		return nil, fmt.Errorf("art model feature_names mismatch")
	}
	for i, name := range w.FeatureNames {
		if name != FeatureNames[i] {
			return nil, fmt.Errorf("art model feature_names mismatch")
		}
	}
	if len(w.Means) != len(FeatureNames) || len(w.Scales) != len(FeatureNames) ||
		len(w.Weights) != len(FeatureNames) {
		return nil, fmt.Errorf("art model weights do not match feature spec")
	}
	scales := make([]float64, len(w.Scales))
	for i, s := range w.Scales {
		if s == 0 {
			s = 1.0
		}
		scales[i] = s
	}
	return &ArtModel{
		Threshold: w.Threshold,
		Intercept: w.Intercept,
		Means:     w.Means,
		Scales:    scales,
		Weights:   w.Weights,
		Metadata:  w.Metadata,
	}, nil
}

// ModelFromDict mirrors ArtModel.from_dict.
func ModelFromDict(data map[string]any) (*ArtModel, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var w weightsFile
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, err
	}
	return modelFromWeights(w)
}

// LoadDefaultModel mirrors load_default_model, from embedded weights.
func LoadDefaultModel() (*ArtModel, error) {
	var w weightsFile
	if err := json.Unmarshal(embeddedWeights, &w); err != nil {
		return nil, err
	}
	return modelFromWeights(w)
}

// ScoreFeatures mirrors score_features: standardized, clipped to
// [-6, 6], dot product in feature order, stable sigmoid.
func (m *ArtModel) ScoreFeatures(features map[string]float64) float64 {
	z := m.Intercept
	for i, name := range FeatureNames {
		standardized := (features[name] - m.Means[i]) / m.Scales[i]
		if standardized < -6.0 {
			standardized = -6.0
		}
		if standardized > 6.0 {
			standardized = 6.0
		}
		z += m.Weights[i] * standardized
	}
	if z >= 0 {
		return 1.0 / (1.0 + math.Exp(-z))
	}
	expZ := math.Exp(z)
	return expZ / (1.0 + expZ)
}

func (m *ArtModel) Score(lines []string) float64 {
	return m.ScoreFeatures(ExtractFeatures(lines))
}

// Verdict mirrors verdict: score plus score >= threshold.
func (m *ArtModel) Verdict(lines []string) (float64, bool) {
	score := m.Score(lines)
	return score, score >= m.Threshold
}

// ShadowLogger is append-only jsonl with one-generation rotation,
// mirroring art_model.ShadowLogger.
type ShadowLogger struct {
	Path     string
	MaxBytes int64
	mu       sync.Mutex
}

func NewShadowLogger(path string, maxBytes int64) *ShadowLogger {
	if maxBytes < 1024 {
		maxBytes = 1024
	}
	return &ShadowLogger{Path: path, MaxBytes: maxBytes}
}

func (l *ShadowLogger) Write(record map[string]any) error {
	line, err := marshalCompact(record)
	if err != nil {
		return err
	}
	if int64(len(line)) > l.MaxBytes {
		// a single record must never defeat the cap
		record = cloneRecord(record)
		record["lines"] = []string{}
		record["lines_omitted_for_size"] = true
		line, err = marshalCompact(record)
		if err != nil {
			return err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if dir := filepath.Dir(l.Path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	var current int64
	if info, err := os.Stat(l.Path); err == nil {
		current = info.Size()
	}
	if current > 0 && current+int64(len(line)) > l.MaxBytes {
		rotated := l.Path + ".1"
		_ = os.Remove(rotated)
		if err := os.Rename(l.Path, rotated); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(l.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(line)
	return err
}

func marshalCompact(record map[string]any) ([]byte, error) {
	// python json.dumps(ensure_ascii=False, separators=(",", ":"))
	// go's encoder escapes <, >, & by default; use an encoder with
	// html escaping off so art lines stay verbatim.
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(record); err != nil {
		return nil, err
	}
	return []byte(buf.String()), nil // Encode adds the newline
}

func cloneRecord(record map[string]any) map[string]any {
	out := make(map[string]any, len(record))
	for k, v := range record {
		out[k] = v
	}
	return out
}

// ShadowRecord mirrors shadow_record. ts <= 0 means now (python
// ts=None); an explicit 0.0 is indistinguishable, and no caller
// passes one.
func ShadowRecord(
	channel, nick string,
	lines []string,
	ruleIsArt bool,
	ruleReason string,
	ruleConfidence, modelScore, modelThreshold, ts float64,
) map[string]any {
	if ts == 0 {
		ts = float64(time.Now().UnixNano()) / 1e9
	}
	modelIsArt := modelScore >= modelThreshold
	return map[string]any{
		"ts":              ts,
		"channel":         channel,
		"nick":            nick,
		"rule_is_art":     ruleIsArt,
		"rule_reason":     ruleReason,
		"rule_confidence": ruleConfidence,
		"model_score":     modelScore,
		"model_threshold": modelThreshold,
		"model_is_art":    modelIsArt,
		"agree":           modelIsArt == ruleIsArt,
		"lines":           append([]string(nil), lines...),
	}
}
