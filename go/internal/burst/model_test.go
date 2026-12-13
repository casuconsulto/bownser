// f5 shadow model, translated from tests/test_art_model.py plus
// float-parity goldens computed from the python model dec 13 2026
// (PYTHONPATH=. python3, load_default_model().score(corpus)).
package burst

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

var shadowChat = []string{
	"that deploy finally went through",
	"nice, did the token verify live?",
	"yep, and the badge shows on canonical",
	"cool, i will poke at it after lunch",
}

func TestFeatureVectorStableAndComplete(t *testing.T) {
	features := ExtractFeatures(gRows())
	if len(features) != len(FeatureNames) {
		t.Fatalf("features %d, want %d", len(features), len(FeatureNames))
	}
	for _, name := range FeatureNames {
		if _, ok := features[name]; !ok {
			t.Fatalf("missing feature %s", name)
		}
	}
	if features["repetition_line_ratio"] <= 0.9 {
		t.Fatalf("repetition_line_ratio = %v", features["repetition_line_ratio"])
	}
	if features["dominant_char_ratio"] <= 0.9 {
		t.Fatalf("dominant_char_ratio = %v", features["dominant_char_ratio"])
	}
	chat := ExtractFeatures(shadowChat)
	if chat["wordlike_token_ratio"] <= 0.6 {
		t.Fatalf("chat wordlike_token_ratio = %v", chat["wordlike_token_ratio"])
	}
	if chat["repetition_line_ratio"] >= 0.1 {
		t.Fatalf("chat repetition_line_ratio = %v", chat["repetition_line_ratio"])
	}
}

func TestEmptyAndSingleLineFeaturesDoNotCrash(t *testing.T) {
	if len(ExtractFeatures(nil)) != len(FeatureNames) {
		t.Fatal("empty features incomplete")
	}
	if len(ExtractFeatures([]string{"hello there"})) != len(FeatureNames) {
		t.Fatal("single-line features incomplete")
	}
}

func TestFixedWeightsDeterministic(t *testing.T) {
	n := len(FeatureNames)
	weights := make([]float64, n)
	for i := range weights {
		weights[i] = 0.01 * float64(i+1)
	}
	model, err := ModelFromDict(map[string]any{
		"version":       1.0,
		"threshold":     0.5,
		"intercept":     -0.25,
		"feature_names": FeatureNames,
		"means":         make([]float64, n),
		"scales":        filled(n, 1.0),
		"weights":       weights,
	})
	if err != nil {
		t.Fatal(err)
	}
	a, b := model.Score(gRows()), model.Score(gRows())
	if a != b || a < 0 || a > 1 {
		t.Fatalf("score %v vs %v", a, b)
	}
}

func filled(n int, v float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestDefaultModelVerdicts(t *testing.T) {
	model, err := LoadDefaultModel()
	if err != nil {
		t.Fatal(err)
	}
	if model.Score(gRows()) < model.Threshold {
		t.Fatalf("g rows score %v < threshold %v", model.Score(gRows()), model.Threshold)
	}
	if model.Score(shadowChat) >= model.Threshold {
		t.Fatalf("chat score %v >= threshold %v", model.Score(shadowChat), model.Threshold)
	}
}

// exact float parity with python on the corpus: same features, same
// dot product order, same sigmoid. tolerance is for libm exp/log
// last-bit differences only.
func TestDefaultModelFloatParityWithPython(t *testing.T) {
	model, err := LoadDefaultModel()
	if err != nil {
		t.Fatal(err)
	}
	corpus := []struct {
		name  string
		lines []string
		want  float64
	}{
		{"g_rows", gRows(), 0.9621964478276039},
		{"chat", shadowChat, 0.0906324983804914},
		{"block", []string{
			"██████╗  ██████╗ ██╗   ██╗███╗   ██╗███████╗",
			"██╔══██╗██╔═══██╗██║   ██║████╗  ██║██╔════╝",
			"██████╔╝██║   ██║██║   ██║██║╚██╗██║╚════██║",
		}, 0.9795543011489389},
		{"figlet", []string{
			"cuuu....uK", "888888888", `8*888**"`, "> .....",
			`Lz" ^888Nu`, "F '8888k", ".. 88888>", "@888L 88888",
		}, 0.5667178623996949},
		{"empty", nil, 0.009708848104956577},
		{"single", []string{"hello there"}, 0.029527273975487326},
		{"color", []string{
			"\x0304R\x0307A\x0308I\x0309N\x0312B\x0313O\x0306W",
			"\x0304R\x0307A\x0308I\x0309N\x0312B\x0313O\x0306W",
			"\x0304R\x0307A\x0308I\x0309N\x0312B\x0313O\x0306W",
			"\x0304R\x0307A\x0308I\x0309N\x0312B\x0313O\x0306W",
		}, 0.16140191659139622},
		{"mixed", []string{
			"gggggggggggg", "lol that was great",
			"anyway what were we saying", "right the deploy thing",
		}, 0.12632224582027762},
	}
	for _, tc := range corpus {
		got := model.Score(tc.lines)
		if math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s score = %.17g, python %.17g", tc.name, got, tc.want)
		}
		// verdict parity is the contract even if floats drift
		if (got >= model.Threshold) != (tc.want >= model.Threshold) {
			t.Errorf("%s verdict differs from python", tc.name)
		}
	}
	if model.Threshold != 0.35 {
		t.Fatalf("threshold = %v", model.Threshold)
	}
}

// the embedded weights copy must never drift from the python
// daemon's file: retraining updates bouncer/art_model_weights.json,
// and this test fails until the go copy is refreshed.
func TestEmbeddedWeightsMatchPythonFile(t *testing.T) {
	pythonFile := filepath.Join("..", "..", "..", "bouncer", "art_model_weights.json")
	want, err := os.ReadFile(pythonFile)
	if err != nil {
		t.Skipf("python weights not reachable from test dir: %v", err)
	}
	if string(want) != string(embeddedWeights) {
		t.Fatal("embedded art_model_weights.json differs from bouncer/art_model_weights.json; re-copy it")
	}
}

func TestShadowLoggerWritesAndRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shadow.ndjson")
	logger := NewShadowLogger(path, 500)
	record := map[string]any{
		"ts": 123.0, "channel": "#chan", "nick": "alice",
		"rule_is_art": false, "rule_reason": "normal_text",
		"model_score": 0.1, "model_is_art": false, "agree": true,
		"lines": []string{string(make([]byte, 0)) + string(bytesOf('x', 200))},
	}
	for range 5 {
		if err := logger.Write(record); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("rotated generation missing: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(data)) > 500 {
		t.Fatalf("shadow log %d bytes > cap 500", len(data))
	}
	lines := splitLines(string(data))
	if len(lines) == 0 {
		t.Fatal("no lines in shadow log")
	}
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if last["nick"] != "alice" {
		t.Fatalf("last record nick = %v", last["nick"])
	}
}

func bytesOf(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func TestShadowRecordShape(t *testing.T) {
	rec := ShadowRecord("#chan", "alice", []string{"hi"}, false, "normal_text", 0.0, 0.99, 0.5, 123.0)
	if rec["ts"] != 123.0 || rec["channel"] != "#chan" || rec["nick"] != "alice" {
		t.Fatalf("record = %v", rec)
	}
	if rec["model_is_art"] != true || rec["agree"] != false {
		t.Fatalf("verdict fields = %v", rec)
	}
}
