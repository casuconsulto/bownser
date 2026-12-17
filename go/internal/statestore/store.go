package statestore

// file persistence (STATE-STORE.md storage): one atomic json
// file per user per document under the daemon state dir,
// state/<user>/layout.json — write-temp + fsync + rename +
// dir fsync, rev inside the file, mutex in process. honest at
// this scale (two users, tiny docs); the api is the contract,
// the file layout is not. when bownser's per-service sqlite
// lands, this becomes state_docs(user, name, rev, doc,
// updated_at) behind the same surface.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Record is one stored document: rev 0 + nil Doc = never
// written.
type Record struct {
	Rev       int64           `json:"rev"`
	Doc       json.RawMessage `json:"doc"`
	Client    string          `json:"client,omitempty"`
	UpdatedAt string          `json:"updated_at,omitempty"`
}

// ConflictError is a stale base_rev (api 409): Current is the
// server record so the client can re-render immediately.
type ConflictError struct{ Current Record }

func (e *ConflictError) Error() string {
	return fmt.Sprintf("stale base_rev: server is at rev %d", e.Current.Rev)
}

// Store owns the layout documents under Dir. DefaultUser
// resolves legacy entry ids on write. Now is a test seam.
type Store struct {
	Dir         string
	DefaultUser string
	Now         func() time.Time
	Logf        func(format string, args ...any)

	mu    sync.Mutex
	cache map[string]Record // user -> record, loaded lazily
}

// New builds a store rooted at dir (created lazily on first
// write, so constructing a daemon never touches disk).
func New(dir, defaultUser string) *Store {
	return &Store{Dir: dir, DefaultUser: defaultUser,
		Now: time.Now, cache: map[string]Record{}}
}

func (s *Store) path(user string) (string, error) {
	if !userSegmentRe.MatchString(user) {
		return "", fmt.Errorf("bad user name %q", user)
	}
	return filepath.Join(s.Dir, user, "layout.json"), nil
}

// loadLocked returns the user's record from cache or disk.
// a missing file is rev 0 / nil doc. a corrupt file is an
// error, never silently reset: the doc is the user's
// arrangement and overwriting it on a parse hiccup would be
// data loss dressed as recovery.
func (s *Store) loadLocked(user string) (Record, error) {
	if rec, ok := s.cache[user]; ok {
		return rec, nil
	}
	path, err := s.path(user)
	if err != nil {
		return Record{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		rec := Record{Rev: 0, Doc: nil}
		s.cache[user] = rec
		return rec, nil
	}
	if err != nil {
		return Record{}, err
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return Record{}, fmt.Errorf("state store: %s is corrupt: %w", path, err)
	}
	if rec.Rev < 0 {
		return Record{}, fmt.Errorf("state store: %s has negative rev %d", path, rec.Rev)
	}
	s.cache[user] = rec
	return rec, nil
}

// Get returns the user's current layout record.
func (s *Store) Get(user string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(user)
}

// Put is the rev-checked write: baseRev must equal the
// current rev or the write conflicts (409 with the server
// record). the doc is validated + normalized before anything
// persists; a validation failure changes nothing. on success
// the file is fsynced before the new rev is returned
// (fsync-before-ack, same posture as the outbox journal).
func (s *Store) Put(user string, baseRev int64, rawDoc json.RawMessage, client string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.loadLocked(user)
	if err != nil {
		return Record{}, err
	}
	if baseRev != current.Rev {
		return Record{}, &ConflictError{Current: current}
	}
	doc, err := ParseLayout(rawDoc, s.DefaultUser)
	if err != nil {
		return Record{}, err
	}
	normalized, err := json.Marshal(doc)
	if err != nil {
		return Record{}, err
	}
	now := s.Now
	if now == nil {
		now = time.Now
	}
	rec := Record{
		Rev:       current.Rev + 1,
		Doc:       normalized,
		Client:    client,
		UpdatedAt: now().UTC().Format(time.RFC3339),
	}
	if err := s.persistLocked(user, rec); err != nil {
		return Record{}, err
	}
	s.cache[user] = rec
	if s.Logf != nil {
		s.Logf("state: layout user=%s rev=%d client=%q bytes=%d",
			user, rec.Rev, client, len(normalized))
	}
	return rec, nil
}

func (s *Store) persistLocked(user string, rec Record) error {
	path, err := s.path(user)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".layout-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	// fsync the directory so the rename itself is durable.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
