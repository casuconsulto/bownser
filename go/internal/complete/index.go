package complete

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// Index is a compact tf-idf inverted index over one user's
// corpus: vocab -> token id, idf per token, postings as int32
// doc ids. sized for the daemon memory cap (48M high / 80M max):
// 20k docs is ~1-2MB of text + well under 1MB of index.
type Index struct {
	docs     []string
	lower    []string
	vocab    map[string]int32
	idf      []float32
	postings [][]int32
	docLen   []float32 // sqrt(unique tokens), score normalizer
}

type Hit struct {
	Text  string
	Score float64
}

func tokenize(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) >= 2 {
			out = append(out, string(cur))
		}
		cur = cur[:0]
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'' {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func BuildIndex(docs []string) *Index {
	ix := &Index{
		docs:  docs,
		lower: make([]string, len(docs)),
		vocab: map[string]int32{},
	}
	df := []int32{}
	docTokens := make([][]int32, len(docs))
	for i, doc := range docs {
		ix.lower[i] = strings.ToLower(doc)
		seen := map[int32]bool{}
		for _, tok := range tokenize(doc) {
			id, ok := ix.vocab[tok]
			if !ok {
				id = int32(len(df))
				ix.vocab[tok] = id
				df = append(df, 0)
			}
			if !seen[id] {
				seen[id] = true
				docTokens[i] = append(docTokens[i], id)
				df[id]++
			}
		}
	}
	n := float64(len(docs))
	ix.idf = make([]float32, len(df))
	ix.postings = make([][]int32, len(df))
	for id, d := range df {
		ix.idf[id] = float32(math.Log(1 + n/float64(d)))
		ix.postings[id] = make([]int32, 0, d)
	}
	ix.docLen = make([]float32, len(docs))
	for i, toks := range docTokens {
		ix.docLen[i] = float32(math.Sqrt(float64(len(toks))))
		if ix.docLen[i] == 0 {
			ix.docLen[i] = 1
		}
		for _, id := range toks {
			ix.postings[id] = append(ix.postings[id], int32(i))
		}
	}
	return ix
}

func (ix *Index) Len() int { return len(ix.docs) }

// Search returns the top-k corpus messages lexically similar to
// the prefix: sum of idf over matched unique query tokens,
// normalized by doc length, with a phrase bonus when the doc
// contains the prefix's last words verbatim (the strongest
// signal that this exact thought was said before).
func (ix *Index) Search(prefix string, k int) []Hit {
	if ix == nil || len(ix.docs) == 0 || k <= 0 {
		return nil
	}
	qtoks := tokenize(prefix)
	if len(qtoks) == 0 {
		return nil
	}
	// query weight: later tokens matter more (the thought's tail
	// is what is being continued).
	weights := map[int32]float64{}
	for i, tok := range qtoks {
		if id, ok := ix.vocab[tok]; ok {
			weights[id] += 0.5 + 0.5*float64(i+1)/float64(len(qtoks))
		}
	}
	if len(weights) == 0 {
		return nil
	}
	scores := map[int32]float64{}
	for id, w := range weights {
		for _, doc := range ix.postings[id] {
			scores[doc] += w * float64(ix.idf[id])
		}
	}
	phrase := phraseTail(prefix)
	type scored struct {
		doc   int32
		score float64
	}
	ranked := make([]scored, 0, len(scores))
	for doc, s := range scores {
		s /= float64(ix.docLen[doc])
		if phrase != "" && strings.Contains(ix.lower[doc], phrase) {
			s *= 2
		}
		ranked = append(ranked, scored{doc, s})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].doc > ranked[j].doc // newer wins ties
	})
	if len(ranked) > k {
		ranked = ranked[:k]
	}
	hits := make([]Hit, len(ranked))
	for i, r := range ranked {
		hits[i] = Hit{Text: ix.docs[r.doc], Score: r.score}
	}
	return hits
}

// phraseTail: last up-to-3 words of the prefix, lowercased, for
// verbatim-containment bonus. empty when too short to mean much.
func phraseTail(prefix string) string {
	words := strings.Fields(strings.ToLower(strings.TrimSpace(prefix)))
	if len(words) > 3 {
		words = words[len(words)-3:]
	}
	phrase := strings.Join(words, " ")
	if len(phrase) < 8 {
		return ""
	}
	return phrase
}

// Continuation finds a corpus message that literally starts with
// the prefix (case-insensitive) and returns the rest. the
// retrieval-only completion: exact words said before.
func (ix *Index) Continuation(prefix string) (string, bool) {
	if ix == nil {
		return "", false
	}
	p := strings.ToLower(prefix)
	if len(strings.TrimSpace(p)) < 4 {
		return "", false
	}
	best := -1
	for i, low := range ix.lower {
		if strings.HasPrefix(low, p) && len(ix.docs[i]) > len(prefix) {
			best = i // keep scanning: newest match wins
		}
	}
	if best < 0 {
		return "", false
	}
	return ix.docs[best][len(prefix):], true
}
