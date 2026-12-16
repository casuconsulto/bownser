// package complete is f34 slice 1: typing autocomplete corpus +
// lexical retrieval + model leg. corpus is the session user's own
// messages only (archive own-messages + sent-ledger), stored on
// the daemon host 0600 outside git; contents never log, counts
// only. retrieval is in-daemon tf-idf over a compact inverted
// index (zero-dep, bounded memory under the daemon's cap). the
// model leg is 343-harness with an explicit local model
// (lfm2:latest) — never autopick, never cloud.
package complete

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// MaxCorpusDocs bounds per-user corpus + index memory.
const MaxCorpusDocs = 20000

var (
	urlRe    = regexp.MustCompile(`(?i)\b(?:https?://|www\.)\S+`)
	botCmdRe = regexp.MustCompile(`^[!.$~][a-zA-Z][\w-]*(\s|$)`)
	spaceRe  = regexp.MustCompile(`\s+`)
)

// KeepMessage is the corpus filter: own voice only. excludes
// commands, bot invocations, url-only lines, quoted lines, art
// blocks (high non-alphanumeric ratio / block glyphs), and
// paste-length blocks. deliberately conservative — a dropped
// real message costs little, a pasted log in the corpus teaches
// the ghost to paste logs.
func KeepMessage(text string) bool {
	t := strings.TrimSpace(text)
	if len([]rune(t)) < 3 {
		return false
	}
	if strings.HasPrefix(t, "/") || strings.HasPrefix(t, ">") {
		return false
	}
	if botCmdRe.MatchString(t) {
		return false
	}
	// paste-length: irc lines cap ~450 bytes; a corpus doc is a
	// chat message, not a block.
	if len(t) > 320 || len(strings.Fields(t)) > 48 {
		return false
	}
	// url-only (or urls + a stray word)
	rest := strings.TrimSpace(urlRe.ReplaceAllString(t, " "))
	if rest == "" || (strings.Contains(t, "://") && len(strings.Fields(rest)) <= 1 && len(rest) <= 12) {
		return false
	}
	// art: block/box glyphs, or mostly non-alphanumeric.
	alpha, total := 0, 0
	for _, r := range t {
		if unicode.IsSpace(r) {
			continue
		}
		total++
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alpha++
		}
		if r >= 0x2500 && r <= 0x25FF { // box/block/geometric
			return false
		}
	}
	if total > 0 && float64(alpha)/float64(total) < 0.55 {
		return false
	}
	return true
}

// ArchiveSource is one session's ndjson archive namespace.
type ArchiveSource struct {
	Dir  string
	Nick string
}

type archiveRow struct {
	Type  string `json:"type"`
	Nick  string `json:"nick"`
	Text  string `json:"text"`
	IsArt bool   `json:"is_art"`
}

type ledgerRow struct {
	User string `json:"user"`
	Text string `json:"text"`
}

// ExtractCorpus reads own messages from archive namespaces
// (privmsg/action by own nick, art excluded) plus the sent
// ledger, filters, dedupes (normalized), and keeps the newest
// maxDocs. chronological within each source; archive first,
// ledger last (ledger is the freshest record of sends).
func ExtractCorpus(sources []ArchiveSource, ledgerPath string, maxDocs int) []string {
	if maxDocs <= 0 {
		maxDocs = MaxCorpusDocs
	}
	seen := map[string]bool{}
	var out []string
	add := func(text string) {
		t := spaceRe.ReplaceAllString(strings.TrimSpace(text), " ")
		if !KeepMessage(t) {
			return
		}
		key := strings.ToLower(t)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, t)
	}
	for _, src := range sources {
		entries, err := os.ReadDir(src.Dir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "irc-") && strings.HasSuffix(e.Name(), ".ndjson") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names) // daily files, chronological
		for _, name := range names {
			scanLines(filepath.Join(src.Dir, name), func(line []byte) {
				var row archiveRow
				if json.Unmarshal(line, &row) != nil || row.IsArt {
					return
				}
				if row.Type != "privmsg" && row.Type != "action" {
					return
				}
				if !strings.EqualFold(row.Nick, src.Nick) {
					return
				}
				add(row.Text)
			})
		}
	}
	if ledgerPath != "" {
		// active file + rotated siblings share the user prefix;
		// the caller passes the active path, rotations beside it.
		for _, path := range ledgerFiles(ledgerPath) {
			scanLines(path, func(line []byte) {
				var row ledgerRow
				if json.Unmarshal(line, &row) == nil {
					add(row.Text)
				}
			})
		}
	}
	if len(out) > maxDocs {
		out = out[len(out)-maxDocs:]
	}
	return out
}

// ledgerFiles: rotated <user>.<first>-<last>.ndjson oldest-first,
// then the active <user>.ndjson (mirrors sentledger.files).
func ledgerFiles(active string) []string {
	dir, base := filepath.Dir(active), filepath.Base(active)
	user := strings.TrimSuffix(base, ".ndjson")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{active}
	}
	type rot struct {
		first int
		path  string
	}
	var rots []rot
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, user+".") || !strings.HasSuffix(name, ".ndjson") || name == base {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, user+"."), ".ndjson")
		firstStr, _, ok := strings.Cut(mid, "-")
		if !ok {
			continue
		}
		n := 0
		for _, c := range firstStr {
			if c < '0' || c > '9' {
				n = -1
				break
			}
			n = n*10 + int(c-'0')
		}
		if n >= 0 {
			rots = append(rots, rot{n, filepath.Join(dir, name)})
		}
	}
	sort.Slice(rots, func(i, j int) bool { return rots[i].first < rots[j].first })
	out := make([]string, 0, len(rots)+1)
	for _, r := range rots {
		out = append(out, r.path)
	}
	return append(out, active)
}

func scanLines(path string, fn func([]byte)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		if len(sc.Bytes()) > 0 {
			fn(sc.Bytes())
		}
	}
}
