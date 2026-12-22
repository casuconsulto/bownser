package daemon

// f29 child history/search: the python archive service indexes
// only the primary (oz) namespace. child users' history is their
// ndjson namespace (logs/users/<user>/<server>/irc-*.ndjson),
// read directly here — bounded newest-first scan, rows passed
// through raw in the same shape the archive service returns.
// never oz's rows for a child conversation, never a child's rows
// for oz (apiserver scoping decides who may ask; this decides
// whose namespace answers).

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/casuconsulto/bownser/go/internal/apiserver"
)

// scan cap: newest files first until this many bytes read. a
// child namespace is small (one identity's channels); the cap
// keeps a pathological archive from stalling the api.
const childArchiveScanCap = 32 << 20

type ndjsonRow struct {
	raw     json.RawMessage
	ts      float64
	channel string
	nick    string
	text    string
	typ     string
}

// childRows reads the session's ndjson namespace newest-first,
// keeping rows matching keep(), until want rows collected or the
// scan cap hits. returns rows newest-first + whether more
// matching rows may exist beyond what was collected/scanned.
func (d *Daemon) childRows(want int, keep func(*ndjsonRow) bool) ([]ndjsonRow, bool) {
	entries, err := os.ReadDir(d.cfg.LogDir)
	if err != nil {
		return nil, false
	}
	var files []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "irc-") && strings.HasSuffix(name, ".ndjson") {
			files = append(files, name)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(files))) // newest date first
	var out []ndjsonRow
	scanned := int64(0)
	for _, name := range files {
		path := filepath.Join(d.cfg.LogDir, name)
		if info, err := os.Stat(path); err == nil {
			scanned += info.Size()
		}
		rows := readNdjsonFile(path)
		// within a file, later lines are newer
		for i := len(rows) - 1; i >= 0; i-- {
			if keep(&rows[i]) {
				out = append(out, rows[i])
				if len(out) > want {
					return out, true
				}
			}
		}
		if scanned >= childArchiveScanCap {
			return out, true
		}
	}
	return out, false
}

func readNdjsonFile(path string) []ndjsonRow {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var rows []ndjsonRow
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var probe struct {
			TS      float64 `json:"ts"`
			Channel string  `json:"channel"`
			Nick    string  `json:"nick"`
			Text    string  `json:"text"`
			Type    string  `json:"type"`
		}
		if json.Unmarshal(line, &probe) != nil {
			continue // torn/corrupt line: skip, never wedge history
		}
		raw := make(json.RawMessage, len(line))
		copy(raw, line)
		rows = append(rows, ndjsonRow{
			raw: raw, ts: probe.TS, channel: probe.Channel,
			nick: probe.Nick, text: probe.Text, typ: probe.Type,
		})
	}
	return rows
}

// childHistory: ascending page like the archive service — the
// newest `limit` rows below beforeTS, returned oldest-first.
func (d *Daemon) childHistory(channel string, beforeTS float64, hasBefore bool, limit int) apiserver.Page {
	rows, more := d.childRows(limit, func(r *ndjsonRow) bool {
		if r.channel != channel {
			return false
		}
		return !hasBefore || r.ts < beforeTS
	})
	hasMore := more
	if len(rows) > limit {
		rows = rows[:limit]
		hasMore = true
	}
	msgs := make([]json.RawMessage, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		msgs = append(msgs, rows[i].raw)
	}
	return apiserver.Page{Messages: msgs, HasMore: hasMore}
}

// predicateMatch applies the structured predicate to one child
// row; same semantics as archive_index.search_predicate.
func predicateMatch(pred apiserver.SearchPredicate, r *ndjsonRow) bool {
	if r.typ == "names" || r.typ == "names_end" {
		return false
	}
	if pred.Q != "" {
		needle := strings.ToLower(pred.Q)
		if !strings.Contains(strings.ToLower(r.text), needle) &&
			!strings.Contains(strings.ToLower(r.nick), needle) {
			return false
		}
	}
	if len(pred.Types) > 0 && !containsFold(pred.Types, r.typ, false) {
		return false
	}
	if len(pred.TypesExclude) > 0 && containsFold(pred.TypesExclude, r.typ, false) {
		return false
	}
	if len(pred.NickIn) > 0 && !containsFold(pred.NickIn, r.nick, true) {
		return false
	}
	if len(pred.NickNotIn) > 0 && containsFold(pred.NickNotIn, r.nick, true) {
		return false
	}
	if len(pred.Channels) > 0 && !containsFold(pred.Channels, r.channel, true) {
		return false
	}
	if pred.TextContains != "" &&
		!strings.Contains(strings.ToLower(r.text), strings.ToLower(pred.TextContains)) {
		return false
	}
	if pred.TextWord != "" {
		re := regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])` +
			regexp.QuoteMeta(pred.TextWord) + `([^A-Za-z0-9_]|$)`)
		if !re.MatchString(r.text) {
			return false
		}
	}
	if pred.SinceTS != nil && r.ts < *pred.SinceTS {
		return false
	}
	if pred.UntilTS != nil && r.ts > *pred.UntilTS {
		return false
	}
	return true
}

func containsFold(items []string, value string, fold bool) bool {
	for _, item := range items {
		if fold {
			if strings.EqualFold(item, value) {
				return true
			}
		} else if item == value {
			return true
		}
	}
	return false
}

// childSearch: structured predicate over the child's ndjson
// rows, newest first (archive service shape). Filtering happens
// during the scan, before the limit collects rows.
func (d *Daemon) childSearch(pred apiserver.SearchPredicate, channel string, beforeTS float64, hasBefore bool, limit int) apiserver.Page {
	rows, more := d.childRows(limit, func(r *ndjsonRow) bool {
		if channel != "" && r.channel != channel {
			return false
		}
		if hasBefore && r.ts >= beforeTS {
			return false
		}
		return predicateMatch(pred, r)
	})
	hasMore := more
	if len(rows) > limit {
		rows = rows[:limit]
		hasMore = true
	}
	msgs := make([]json.RawMessage, 0, len(rows))
	for _, r := range rows {
		msgs = append(msgs, r.raw)
	}
	return apiserver.Page{Messages: msgs, HasMore: hasMore}
}
