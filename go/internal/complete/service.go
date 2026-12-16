package complete

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// UserSources locates one user's corpus material on the daemon
// host: archive namespaces (per server) + sent-ledger file.
type UserSources struct {
	Archives   []ArchiveSource
	LedgerPath string
}

type Options struct {
	// Dir holds per-user corpus files + prefs.json, 0700/0600,
	// outside git. empty = in-memory only (tests/dev).
	Dir string
	// Model is the model leg; nil = retrieval only.
	Model Model
	// KillSwitch is BOWNSER_COMPLETE=off: endpoint answers empty
	// for everyone, prefs still readable.
	KillSwitch bool
	// Timeout caps the model wait (zero = 800ms inline budget).
	Timeout time.Duration
	// ReplyTimeout caps the slice-2 whole-reply model wait
	// (zero = 6s; a deliberate press, not typing).
	ReplyTimeout time.Duration
	// Sources per user for corpus extraction/refresh.
	Sources map[string]UserSources
	Logf    func(format string, args ...any)
	Now     func() time.Time
}

// Result of one completion attempt. Source: model|retrieval|none.
// Reason is set when Source is none (disabled|kill_switch|
// rate_limited|no_corpus|empty) — cheap refuse, typing never
// blocks or errors visibly.
type Result struct {
	Completion string
	Source     string
	Reason     string
}

var userNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

type userCorpus struct {
	docs  []string
	index *Index
	seen  map[string]bool
}

type Service struct {
	dir          string
	model        Model
	killSwitch   bool
	timeout      time.Duration
	replyTimeout time.Duration
	sources      map[string]UserSources
	logf         func(format string, args ...any)
	now          func() time.Time

	ratePerMinute      int
	replyRatePerMinute int

	mu        sync.Mutex
	enabled   map[string]bool
	corpora   map[string]*userCorpus
	hits      map[string][]time.Time // rate window per user
	replyHits map[string][]time.Time // slice-2 reply rate window
}

func NewService(opts Options) (*Service, error) {
	s := &Service{
		dir:           opts.Dir,
		model:         opts.Model,
		killSwitch:    opts.KillSwitch,
		timeout:       opts.Timeout,
		replyTimeout:  opts.ReplyTimeout,
		sources:       opts.Sources,
		logf:          opts.Logf,
		now:           opts.Now,
		ratePerMinute: 300, // well above typing rate, cheap refuse past it
		// a reply press holds the model for seconds; 30/min is
		// far above deliberate human use, far below a queue flood
		replyRatePerMinute: 30,
		enabled:            map[string]bool{},
		corpora:            map[string]*userCorpus{},
		hits:               map[string][]time.Time{},
		replyHits:          map[string][]time.Time{},
	}
	if s.timeout <= 0 {
		s.timeout = 800 * time.Millisecond
	}
	if s.replyTimeout <= 0 {
		s.replyTimeout = 6 * time.Second
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.logf == nil {
		s.logf = func(string, ...any) {}
	}
	if s.dir != "" {
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return nil, err
		}
		_ = os.Chmod(s.dir, 0o700)
		s.loadPrefs()
	}
	return s, nil
}

// Available: feature can serve at all (kill switch off).
func (s *Service) Available() bool { return !s.killSwitch }

func (s *Service) Enabled(user string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabled[user]
}

// SetEnabled persists the per-user opt-in (default off).
func (s *Service) SetEnabled(user string, on bool) error {
	if !userNameRe.MatchString(user) {
		return fmt.Errorf("complete: bad user name")
	}
	s.mu.Lock()
	s.enabled[user] = on
	err := s.savePrefsLocked()
	s.mu.Unlock()
	if err == nil && on {
		// first opt-in builds the corpus now, not at next refresh
		go s.RefreshUser(user)
	}
	return err
}

func (s *Service) prefsPath() string { return filepath.Join(s.dir, "prefs.json") }

func (s *Service) loadPrefs() {
	data, err := os.ReadFile(s.prefsPath())
	if err != nil {
		return
	}
	var doc struct {
		Enabled map[string]bool `json:"enabled"`
	}
	if json.Unmarshal(data, &doc) == nil {
		for u, on := range doc.Enabled {
			s.enabled[u] = on
		}
	}
}

func (s *Service) savePrefsLocked() error {
	if s.dir == "" {
		return nil
	}
	data, err := json.MarshalIndent(map[string]any{"enabled": s.enabled}, "", "  ")
	if err != nil {
		return err
	}
	return writeFile0600(s.prefsPath(), append(data, '\n'))
}

func writeFile0600(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".complete-*.tmp")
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
	return os.Rename(tmpName, path)
}

// SetCorpus installs a user's corpus + index and persists it
// 0600 (counts logged, contents never).
func (s *Service) SetCorpus(user string, docs []string) {
	uc := &userCorpus{docs: docs, index: BuildIndex(docs), seen: map[string]bool{}}
	for _, d := range docs {
		uc.seen[strings.ToLower(d)] = true
	}
	s.mu.Lock()
	s.corpora[user] = uc
	s.mu.Unlock()
	if s.dir != "" && userNameRe.MatchString(user) {
		var b strings.Builder
		for _, d := range docs {
			line, _ := json.Marshal(d)
			b.Write(line)
			b.WriteByte('\n')
		}
		if err := writeFile0600(filepath.Join(s.dir, user+".ndjson"), []byte(b.String())); err != nil {
			s.logf("complete: corpus persist failed for %s: %v", user, err)
		}
	}
	s.logf("complete: corpus user=%s docs=%d", user, len(docs))
}

func (s *Service) CorpusCount(user string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if uc := s.corpora[user]; uc != nil {
		return len(uc.docs)
	}
	return 0
}

// RefreshUser re-extracts one user's corpus from archive +
// ledger. refresh mechanism (decided slice 1): daemon startup,
// hourly periodic, on opt-in, plus on-send append (Add) so the
// freshest own message is retrievable immediately; the periodic
// pass also catches messages sent from other clients that only
// exist in the archive.
func (s *Service) RefreshUser(user string) {
	src, ok := s.sources[user]
	if !ok {
		return
	}
	docs := ExtractCorpus(src.Archives, src.LedgerPath, MaxCorpusDocs)
	if len(docs) == 0 && s.CorpusCount(user) > 0 {
		// archive unreadable/empty must not wipe a live corpus
		s.logf("complete: refresh user=%s extracted 0, keeping existing corpus", user)
		return
	}
	s.SetCorpus(user, docs)
}

func (s *Service) RefreshAll() {
	for user := range s.sources {
		s.RefreshUser(user)
	}
}

// Add is the on-send append: filtered, deduped, index rebuilt.
// rebuild is O(corpus) but sends are human-paced and the index
// is compact; measured before optimizing.
func (s *Service) Add(user, text string) {
	t := spaceRe.ReplaceAllString(strings.TrimSpace(text), " ")
	if !KeepMessage(t) {
		return
	}
	s.mu.Lock()
	uc := s.corpora[user]
	if uc == nil {
		s.mu.Unlock()
		return // no corpus built yet; refresh will catch it via ledger
	}
	if uc.seen[strings.ToLower(t)] {
		s.mu.Unlock()
		return
	}
	docs := append(append([]string(nil), uc.docs...), t)
	if len(docs) > MaxCorpusDocs {
		docs = docs[len(docs)-MaxCorpusDocs:]
	}
	s.mu.Unlock()
	s.SetCorpus(user, docs)
}

func (s *Service) allowRate(user string) bool {
	return s.allowWindow(s.hits, user, s.ratePerMinute)
}

// allowReplyRate is the slice-2 sub-cap on top of the shared
// typing bucket: each reply press holds the model for seconds.
func (s *Service) allowReplyRate(user string) bool {
	return s.allowWindow(s.replyHits, user, s.replyRatePerMinute)
}

func (s *Service) allowWindow(windows map[string][]time.Time, user string, capPerMinute int) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	hits := windows[user][:0]
	for _, t := range windows[user] {
		if t.After(cutoff) {
			hits = append(hits, t)
		}
	}
	if len(hits) >= capPerMinute {
		windows[user] = hits
		return false
	}
	windows[user] = append(hits, now)
	return true
}

// Complete serves one inline completion for the session user.
// never errors: every failure is an empty completion.
func (s *Service) Complete(ctx context.Context, user, prefix string) Result {
	if s.killSwitch {
		return Result{Source: "none", Reason: "kill_switch"}
	}
	if !s.Enabled(user) {
		return Result{Source: "none", Reason: "disabled"}
	}
	if len(strings.TrimSpace(prefix)) < 2 {
		return Result{Source: "none", Reason: "empty"}
	}
	if !s.allowRate(user) {
		return Result{Source: "none", Reason: "rate_limited"}
	}
	s.mu.Lock()
	uc := s.corpora[user]
	s.mu.Unlock()
	var hits []Hit
	if uc != nil {
		hits = uc.index.Search(prefix, 4)
	}
	if s.model != nil {
		mctx, cancel := context.WithTimeout(ctx, s.timeout)
		raw, err := s.model.Complete(mctx, user, BuildPrompt(prefix, hits))
		cancel()
		if err == nil {
			if trimmed := TrimCompletion(raw, prefix, hits); trimmed != "" {
				return Result{Completion: trimmed, Source: "model"}
			}
		}
		// timeout/down/empty: fall through to retrieval, never
		// surface an error to typing.
	}
	if uc != nil {
		if cont, ok := uc.index.Continuation(prefix); ok {
			if trimmed := TrimCompletion(cont, prefix, hits); trimmed != "" {
				return Result{Completion: trimmed, Source: "retrieval"}
			}
		}
	}
	return Result{Source: "none", Reason: "empty"}
}
