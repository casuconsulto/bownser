// package sentledger is f33: append-only, per-user, hash-chained
// record of every legitimate message send, written at the outbox
// ack seam (wire send succeeded) so every send path inherits it —
// hardchats ws, kv outbox rollback, api send, slash-command-
// generated sends, the future /ai mention shim (f30), the tacitus
// drive api (f29). purpose: "did i actually say that, exactly,
// then" answerable from our own record.
//
// shape: one ndjson file per user (<dir>/<user>.ndjson, 0600, dir
// 0700), rotation by size to <user>.<first>-<last>.ndjson with
// chain continuity across files. no compaction, no deletion —
// rotation is the only file operation. each record carries
// prev_hash + hash (sha256 over prev + canonical fields) and the
// sha256 of the text alone, so tampering with any field breaks
// verification at that record. append fsyncs before returning.
package sentledger

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

var ErrChainBroken = errors.New("sent-ledger chain broken")

var userRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Record is one sent message. Seq/Hash/PrevHash/TextHash are
// assigned by Append; callers set the rest.
type Record struct {
	Seq      uint64  `json:"seq"`
	TS       float64 `json:"ts"`
	User     string  `json:"user"`
	Server   string  `json:"server"`
	Channel  string  `json:"channel"` // channel or dm target nick
	Text     string  `json:"text"`
	TextHash string  `json:"text_hash"`
	Source   string  `json:"source"` // ws|kv|api|ui|command
	OutboxID string  `json:"outbox_id,omitempty"`
	PrevHash string  `json:"prev_hash,omitempty"`
	Hash     string  `json:"hash"`
}

type Options struct {
	// MaxBytes rotates the active file past this size.
	// zero = 8MiB.
	MaxBytes int64
}

type userState struct {
	seq  uint64
	hash string
	size int64
	// firstSeq of the active file (for the rotated name)
	firstSeq uint64
	loaded   bool
}

type Ledger struct {
	dir  string
	opts Options
	mu   sync.Mutex
	by   map[string]*userState
}

func Open(dir string, opts Options) (*Ledger, error) {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = 8 << 20
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// an existing dir (box logs/ family) may be looser; the
	// ledger dir holds message text at rest, tighten it.
	if info, err := os.Stat(dir); err == nil && info.Mode().Perm()&0o077 != 0 {
		_ = os.Chmod(dir, 0o700)
	}
	return &Ledger{dir: dir, opts: opts, by: map[string]*userState{}}, nil
}

func TextHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func recordHash(r Record) string {
	h := sha256.New()
	// canonical: prev, then every field length-prefixed by \x00
	// separators (text may contain anything except \x00 post-
	// sanitization; separators still make field boundaries exact
	// for the fields before text, and text_hash pins text).
	parts := []string{r.PrevHash, strconv.FormatUint(r.Seq, 10),
		strconv.FormatFloat(r.TS, 'f', -1, 64), r.User, r.Server,
		r.Channel, r.TextHash, r.Source, r.OutboxID}
	h.Write([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h.Sum(nil))
}

func (l *Ledger) activePath(user string) string {
	return filepath.Join(l.dir, user+".ndjson")
}

// files returns the user's ledger files oldest-first: rotated
// <user>.<first>-<last>.ndjson sorted by first seq, then active.
func (l *Ledger) files(user string) ([]string, error) {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return nil, err
	}
	type rotated struct {
		first uint64
		path  string
	}
	var rots []rotated
	prefix := user + "."
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".ndjson") {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".ndjson")
		if mid == "" {
			continue // shouldn't happen; active is <user>.ndjson
		}
		firstStr, _, ok := strings.Cut(mid, "-")
		if !ok {
			continue
		}
		first, err := strconv.ParseUint(firstStr, 10, 64)
		if err != nil {
			continue
		}
		rots = append(rots, rotated{first, filepath.Join(l.dir, name)})
	}
	sort.Slice(rots, func(i, j int) bool { return rots[i].first < rots[j].first })
	out := make([]string, 0, len(rots)+1)
	for _, r := range rots {
		out = append(out, r.path)
	}
	if _, err := os.Stat(l.activePath(user)); err == nil {
		out = append(out, l.activePath(user))
	}
	return out, nil
}

func scanFile(path string, fn func(Record) error) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec Record
		if err := json.Unmarshal(line, &rec); err != nil {
			return fmt.Errorf("%w: unreadable record in %s", ErrChainBroken, filepath.Base(path))
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
	return sc.Err()
}

// stateLocked loads (once) the chain tail for a user by scanning
// their files. caller holds l.mu.
func (l *Ledger) stateLocked(user string) (*userState, error) {
	st := l.by[user]
	if st == nil {
		st = &userState{}
		l.by[user] = st
	}
	if st.loaded {
		return st, nil
	}
	files, err := l.files(user)
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		active := path == l.activePath(user)
		err := scanFile(path, func(rec Record) error {
			if rec.Seq >= st.seq {
				st.seq = rec.Seq
				st.hash = rec.Hash
			}
			if active && (st.firstSeq == 0 || rec.Seq < st.firstSeq) {
				st.firstSeq = rec.Seq
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if info, err := os.Stat(l.activePath(user)); err == nil {
		st.size = info.Size()
	}
	st.loaded = true
	return st, nil
}

// Append chains + fsyncs one record. TS zero = caller forgot;
// the daemon always stamps it (kept injectable for tests).
func (l *Ledger) Append(rec Record) (Record, error) {
	if !userRe.MatchString(rec.User) {
		return Record{}, fmt.Errorf("sent-ledger: bad user %q", rec.User)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st, err := l.stateLocked(rec.User)
	if err != nil {
		return Record{}, err
	}
	rec.Seq = st.seq + 1
	rec.PrevHash = st.hash
	rec.TextHash = TextHash(rec.Text)
	rec.Hash = recordHash(rec)
	line, err := json.Marshal(rec)
	if err != nil {
		return Record{}, err
	}
	line = append(line, '\n')
	if st.size > 0 && st.size+int64(len(line)) > l.opts.MaxBytes {
		if err := l.rotateLocked(rec.User, st); err != nil {
			return Record{}, err
		}
	}
	f, err := os.OpenFile(l.activePath(rec.User),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return Record{}, err
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return Record{}, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return Record{}, err
	}
	if err := f.Close(); err != nil {
		return Record{}, err
	}
	if st.firstSeq == 0 {
		st.firstSeq = rec.Seq
	}
	st.seq = rec.Seq
	st.hash = rec.Hash
	st.size += int64(len(line))
	return rec, nil
}

// rotateLocked renames the active file to its seq-range name.
// chain continuity: the next record's prev_hash is the last
// record's hash regardless of file (state carries it).
func (l *Ledger) rotateLocked(user string, st *userState) error {
	first := st.firstSeq
	if first == 0 {
		first = 1
	}
	dst := filepath.Join(l.dir,
		fmt.Sprintf("%s.%06d-%06d.ndjson", user, first, st.seq))
	if err := os.Rename(l.activePath(user), dst); err != nil {
		return err
	}
	if d, err := os.Open(l.dir); err == nil {
		d.Sync()
		d.Close()
	}
	st.size = 0
	st.firstSeq = 0
	return nil
}

// Verify walks the user's whole chain across files.
func (l *Ledger) Verify(user string) error {
	if !userRe.MatchString(user) {
		return fmt.Errorf("sent-ledger: bad user %q", user)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	files, err := l.files(user)
	if err != nil {
		return err
	}
	var prevHash string
	var prevSeq uint64
	for _, path := range files {
		err := scanFile(path, func(rec Record) error {
			if rec.User != user || rec.Seq != prevSeq+1 ||
				rec.PrevHash != prevHash ||
				rec.TextHash != TextHash(rec.Text) ||
				rec.Hash != recordHash(rec) {
				return fmt.Errorf("%w: user %s seq %d",
					ErrChainBroken, user, rec.Seq)
			}
			prevHash = rec.Hash
			prevSeq = rec.Seq
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Query finds the newest record matching exact text + channel in
// [since, until] (0 = unbounded). the chain is verified first: a
// broken chain is an error, never an answer.
func (l *Ledger) Query(user, channel, text string, since, until float64) (Record, bool, error) {
	if err := l.Verify(user); err != nil {
		return Record{}, false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	files, err := l.files(user)
	if err != nil {
		return Record{}, false, err
	}
	var best Record
	found := false
	for _, path := range files {
		err := scanFile(path, func(rec Record) error {
			if rec.Channel != channel || rec.Text != text {
				return nil
			}
			if since > 0 && rec.TS < since {
				return nil
			}
			if until > 0 && rec.TS > until {
				return nil
			}
			best, found = rec, true // scan order = seq order; last wins
			return nil
		})
		if err != nil {
			return Record{}, false, err
		}
	}
	return best, found, nil
}
