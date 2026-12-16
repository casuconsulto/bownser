// package outboxstore is f22: the persistent outbound queue
// under both transports (ws publishes, kv outbox items until f24
// retires kv). storage decision, labeled (dec 14 2026):
//
//   - sqlite via modernc.org/sqlite: pure go but a huge dep tree
//     (translated c, tens of mb of module), breaks the zero-dep
//     module and the ~13mb rss story for a queue with no queries.
//   - sqlite via mattn/go-sqlite3: cgo, breaks the static single-
//     binary build/deploy shape f11 set.
//   - vercel kv: network dependency for a local queue; the queue
//     exists precisely so delivery survives everything else.
//   - chosen: stdlib append-only journal + snapshot compaction.
//     the shape is narrow (pending items, mark-read markers,
//     acked-id tombstones; read = replay all), so the honest
//     implementation is ~300 lines we can reason about.
//
// crash safety: every record is one json line with a crc32 over
// its payload. enqueue/ack/mark_read fsync before returning —
// persist-before-send and ack-after-send are fsync points, not
// hopes. open truncates at the first bad/torn record (nothing
// past corruption is trustworthy) and logs it. compaction writes
// a snapshot to a temp file, fsyncs, renames over the journal,
// fsyncs the directory. at-least-once: crash between wire send
// and journal ack replays the item; duplicate, never loss.
//
// file: 0600 (message text at rest). parent dir created 0700 if
// missing; an existing dir (box logs/) keeps its perms. backup =
// copy the file; rollback = delete it (pending items lost, kv
// items redeliver from kv, ws items are the client's to resend
// by client_id).
package outboxstore

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Item is one persisted outbound unit. ID is the dedupe key:
// "ws:<client_id>" for pubsub publishes, the kv outbox id for
// kv-sourced items. Seq is journal order (per-conversation
// ordering falls out of global order).
type Item struct {
	ID     string `json:"id"`
	Source string `json:"source"` // ws | kv | api
	// f27 routing: which (user, server) connection sends this.
	// empty in pre-f27 journal records = default account/server,
	// filled by normalizeItem on read.
	User     string         `json:"user,omitempty"`
	Server   string         `json:"server,omitempty"`
	ClientID string         `json:"client_id,omitempty"`
	Channel  string         `json:"channel"`
	Text     string         `json:"text"`
	Kind     string         `json:"kind"`
	TS       *float64       `json:"ts,omitempty"`
	Raw      map[string]any `json:"raw,omitempty"`
	Seq      uint64         `json:"seq"`
}

type Options struct {
	// MaxPending bounds pending items; zero = 5000 (ingest
	// buffer parity). overflow refuses, never drops oldest.
	MaxPending int
	// CompactBytes: compact when journal exceeds this and dead
	// records dominate; zero = 256KiB.
	CompactBytes int64
	// Tombstones bounds remembered acked ids; zero = 1000.
	Tombstones int
	// f27: legacy records (no user; mark_read conversation in
	// pre-f27 irc:<server>:<channel> shape) belong to the
	// default account. DefaultUser zero = "oz".
	DefaultUser   string
	DefaultServer string
	Logf          func(format string, args ...any)
}

var ErrFull = errors.New("outbox queue full")

type EnqueueResult int

const (
	Added EnqueueResult = iota
	DuplicatePending
	DuplicateAcked
)

type record struct {
	V            int    `json:"v"`
	Op           string `json:"op"` // enqueue | ack | mark_read | tombstone
	Item         *Item  `json:"item,omitempty"`
	ID           string `json:"id,omitempty"`
	User         string `json:"user,omitempty"` // f27 mark_read owner
	Conversation string `json:"conversation,omitempty"`
	EventID      string `json:"event_id,omitempty"`
}

type envelope struct {
	CRC  string          `json:"crc"`
	Data json.RawMessage `json:"data"`
}

type Store struct {
	mu   sync.Mutex
	path string
	f    *os.File
	opts Options
	logf func(format string, args ...any)

	pending   map[string]*Item
	order     []string // pending ids in seq order
	acked     map[string]bool
	ackedRing []string
	markRead  map[string]map[string]string // user -> conversation -> event id (f27)
	nextSeq   uint64
	bytes     int64 // journal size, for compaction trigger
	dead      int   // records no longer contributing to live state
}

func Open(path string, opts Options) (*Store, error) {
	if opts.MaxPending <= 0 {
		opts.MaxPending = 5000
	}
	if opts.CompactBytes <= 0 {
		opts.CompactBytes = 256 * 1024
	}
	if opts.Tombstones <= 0 {
		opts.Tombstones = 1000
	}
	if opts.DefaultUser == "" {
		opts.DefaultUser = "oz"
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	s := &Store{
		path: path, opts: opts, logf: logf,
		pending: map[string]*Item{}, acked: map[string]bool{},
		markRead: map[string]map[string]string{}, nextSeq: 1,
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	s.f = f
	if info, err := f.Stat(); err == nil {
		s.bytes = info.Size()
	}
	return s, nil
}

// load replays the journal, truncating at the first bad record.
func (s *Store) load() error {
	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var offset int64
	for {
		line, err := r.ReadBytes('\n')
		if len(line) == 0 {
			if err == io.EOF {
				return nil
			}
			return err
		}
		rec, ok := decodeRecord(line)
		if !ok {
			s.logf("outbox journal: truncating at offset %d "+
				"(torn/corrupt record, %d pending recovered)",
				offset, len(s.pending))
			f.Close()
			return os.Truncate(s.path, offset)
		}
		s.apply(rec)
		offset += int64(len(line))
		if err == io.EOF {
			return nil
		}
	}
}

func decodeRecord(line []byte) (record, bool) {
	var env envelope
	if json.Unmarshal(line, &env) != nil {
		return record{}, false
	}
	if fmt.Sprintf("%08x", crc32.ChecksumIEEE(env.Data)) != env.CRC {
		return record{}, false
	}
	var rec record
	if json.Unmarshal(env.Data, &rec) != nil || rec.V != 1 {
		return record{}, false
	}
	return rec, true
}

func encodeRecord(rec record) ([]byte, error) {
	data, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	env := envelope{
		CRC:  fmt.Sprintf("%08x", crc32.ChecksumIEEE(data)),
		Data: data,
	}
	line, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// apply mutates live state from one record (load + live path).
func (s *Store) apply(rec record) {
	switch rec.Op {
	case "enqueue":
		if rec.Item == nil || rec.Item.ID == "" {
			return
		}
		it := rec.Item
		if _, dup := s.pending[it.ID]; dup {
			return
		}
		s.pending[it.ID] = it
		s.order = append(s.order, it.ID)
		if it.Seq >= s.nextSeq {
			s.nextSeq = it.Seq + 1
		}
	case "ack":
		s.removePending(rec.ID)
		s.rememberAcked(rec.ID)
		s.dead += 2 // the enqueue record + this ack
	case "tombstone":
		s.rememberAcked(rec.ID)
	case "mark_read":
		user, conv := s.normalizeMarker(rec.User, rec.Conversation)
		if s.markRead[user] == nil {
			s.markRead[user] = map[string]string{}
		}
		if _, existed := s.markRead[user][conv]; existed {
			s.dead++
		}
		s.markRead[user][conv] = rec.EventID
	}
}

// normalizeMarker maps a stored marker to (user, final-shape
// conversation). pre-f27 records carry no user and the old
// irc:<server>:<channel> id: they are the default account's, and
// the id rewrites to irc:<default>:<server>:<channel> when the
// server segment matches the default server (alias migration,
// no marker loss). other shapes pass through untouched.
func (s *Store) normalizeMarker(user, conv string) (string, string) {
	if user == "" {
		user = s.opts.DefaultUser
	}
	if user == s.opts.DefaultUser && s.opts.DefaultServer != "" {
		prefix := "irc:" + s.opts.DefaultServer + ":"
		if strings.HasPrefix(conv, prefix) {
			conv = "irc:" + user + ":" + s.opts.DefaultServer + ":" +
				strings.TrimPrefix(conv, prefix)
		}
	}
	return user, conv
}

// normalizeItem fills f27 routing defaults on a legacy item.
func (s *Store) normalizeItem(it Item) Item {
	if it.User == "" {
		it.User = s.opts.DefaultUser
	}
	if it.Server == "" {
		it.Server = s.opts.DefaultServer
	}
	return it
}

func (s *Store) removePending(id string) {
	if _, ok := s.pending[id]; !ok {
		return
	}
	delete(s.pending, id)
	for i, oid := range s.order {
		if oid == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

func (s *Store) rememberAcked(id string) {
	if id == "" || s.acked[id] {
		return
	}
	s.acked[id] = true
	s.ackedRing = append(s.ackedRing, id)
	for len(s.ackedRing) > s.opts.Tombstones {
		delete(s.acked, s.ackedRing[0])
		s.ackedRing = s.ackedRing[1:]
	}
}

// append writes + fsyncs one record. caller holds s.mu.
func (s *Store) append(rec record) error {
	line, err := encodeRecord(rec)
	if err != nil {
		return err
	}
	if _, err := s.f.Write(line); err != nil {
		return err
	}
	if err := s.f.Sync(); err != nil {
		return err
	}
	s.bytes += int64(len(line))
	return nil
}

// Enqueue persists item before returning Added. duplicates
// (pending or acked-within-tombstone-window) write nothing.
func (s *Store) Enqueue(item Item) (EnqueueResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pending[item.ID]; ok {
		return DuplicatePending, nil
	}
	if s.acked[item.ID] {
		return DuplicateAcked, nil
	}
	if len(s.pending) >= s.opts.MaxPending {
		return Added, ErrFull
	}
	item.Seq = s.nextSeq
	rec := record{V: 1, Op: "enqueue", Item: &item}
	if err := s.append(rec); err != nil {
		return Added, err
	}
	s.apply(rec)
	s.maybeCompactLocked()
	return Added, nil
}

// Ack journals the ack (fsync) and drops the item from pending.
// unknown ids are a no-op: ack paths race shutdown/replay by
// design and must never wedge.
func (s *Store) Ack(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pending[id]; !ok {
		return nil
	}
	rec := record{V: 1, Op: "ack", ID: id}
	if err := s.append(rec); err != nil {
		return err
	}
	s.apply(rec)
	s.maybeCompactLocked()
	return nil
}

func (s *Store) MarkRead(user, conversation, eventID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, conversation = s.normalizeMarker(user, conversation)
	rec := record{V: 1, Op: "mark_read", User: user,
		Conversation: conversation, EventID: eventID}
	if err := s.append(rec); err != nil {
		return err
	}
	s.apply(rec)
	s.maybeCompactLocked()
	return nil
}

// Pending returns pending items in journal (seq) order.
func (s *Store) Pending() []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Item, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, s.normalizeItem(*s.pending[id]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// Get returns the stored copy of a pending item.
func (s *Store) Get(id string) (Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.pending[id]
	if !ok {
		return Item{}, false
	}
	return s.normalizeItem(*it), true
}

func (s *Store) PendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// MarkReads returns one user's markers ("" = default).
func (s *Store) MarkReads(user string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if user == "" {
		user = s.opts.DefaultUser
	}
	out := make(map[string]string, len(s.markRead[user]))
	for k, v := range s.markRead[user] {
		out[k] = v
	}
	return out
}

// AllMarkReads returns every user's markers (apiserver hello
// seeding; each connection only ever sees its own).
func (s *Store) AllMarkReads() map[string]map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]string, len(s.markRead))
	for user, markers := range s.markRead {
		cp := make(map[string]string, len(markers))
		for k, v := range markers {
			cp[k] = v
		}
		out[user] = cp
	}
	return out
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	return err
}

// maybeCompactLocked rewrites the journal as a snapshot when it
// is big and mostly dead. failure logs and keeps the old journal
// (compaction is hygiene, never correctness).
func (s *Store) maybeCompactLocked() {
	markers := 0
	for _, m := range s.markRead {
		markers += len(m)
	}
	live := len(s.pending) + markers + len(s.ackedRing)
	if s.bytes <= s.opts.CompactBytes || s.dead <= live {
		return
	}
	if err := s.compactLocked(); err != nil {
		s.logf("outbox journal: compaction failed (journal kept): %v", err)
	}
}

func (s *Store) compactLocked() error {
	tmp := s.path + ".tmp"
	tf, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	write := func(rec record) error {
		line, err := encodeRecord(rec)
		if err != nil {
			return err
		}
		_, err = tf.Write(line)
		return err
	}
	// tombstones first (oldest state), then markers, then
	// pending in seq order
	for _, id := range s.ackedRing {
		if err := write(record{V: 1, Op: "tombstone", ID: id}); err != nil {
			tf.Close()
			return err
		}
	}
	users := make([]string, 0, len(s.markRead))
	for u := range s.markRead {
		users = append(users, u)
	}
	sort.Strings(users)
	for _, user := range users {
		convs := make([]string, 0, len(s.markRead[user]))
		for c := range s.markRead[user] {
			convs = append(convs, c)
		}
		sort.Strings(convs)
		for _, c := range convs {
			if err := write(record{V: 1, Op: "mark_read", User: user,
				Conversation: c, EventID: s.markRead[user][c]}); err != nil {
				tf.Close()
				return err
			}
		}
	}
	items := make([]Item, 0, len(s.order))
	for _, id := range s.order {
		items = append(items, *s.pending[id])
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Seq < items[j].Seq })
	for i := range items {
		if err := write(record{V: 1, Op: "enqueue", Item: &items[i]}); err != nil {
			tf.Close()
			return err
		}
	}
	if err := tf.Sync(); err != nil {
		tf.Close()
		return err
	}
	if err := tf.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	syncDir(filepath.Dir(s.path))
	// reopen append handle on the new file
	s.f.Close()
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	s.f = f
	if info, err := f.Stat(); err == nil {
		s.bytes = info.Size()
	}
	s.dead = 0
	return nil
}

func syncDir(dir string) {
	if dir == "" {
		dir = "."
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}
