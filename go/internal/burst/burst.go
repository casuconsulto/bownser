package burst

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/casuconsulto/bownser/go/internal/irc"
)

// caps on art_lines in a summary event, aligned with the hub's
// ingest caps. burst_count stays the true line count.
const (
	ArtLinesMaxLines      = 100
	ArtLinesMaxLineChars  = 600
	ArtLinesMaxTotalChars = 32_000
)

// CapArtLines mirrors cap_art_lines: verbatim lines truncated only
// to fit the caps; a line crossing the total budget is cut at the
// budget and later lines dropped. char counts are runes.
func CapArtLines(lines []string) []string {
	capped := []string{}
	total := 0
	for i, line := range lines {
		if i >= ArtLinesMaxLines {
			break
		}
		runes := []rune(line)
		if len(runes) > ArtLinesMaxLineChars {
			runes = runes[:ArtLinesMaxLineChars]
		}
		remaining := ArtLinesMaxTotalChars - total
		if remaining <= 0 {
			break
		}
		if len(runes) > remaining {
			runes = runes[:remaining]
		}
		capped = append(capped, string(runes))
		total += len(runes)
	}
	return capped
}

// Options mirrors BurstManager.__init__.
type Options struct {
	Emit         func([]*irc.Event)
	Window       time.Duration // default 1.5s, floor 10ms
	Enabled      bool
	MaxBurstSize int // default 100

	ShadowEnabled   bool
	ShadowLogPath   string // default logs/art-model-shadow.ndjson
	ShadowMaxBytes  int64  // default 10MiB
	ShadowScorer    func(lines []string) (float64, error)
	ShadowThreshold *float64 // nil = 0.5 for injected scorer

	Logf func(format string, args ...any)
}

type entry struct {
	channel string
	nick    string
	events  []*irc.Event
	timer   *time.Timer
	gen     int // timer generation, stale timers no-op
}

type key struct{ channel, nick string }

// Manager buffers rapid chat per (channel, nick) and collapses art
// bursts to one summary event; ordinary chat flushes individually.
type Manager struct {
	opts    Options
	logf    func(format string, args ...any)
	mu      sync.Mutex
	buffers map[key]*entry
	running bool

	shadowLogger *ShadowLogger
	shadowModel  *ArtModel
	shadowFailed bool
}

func NewManager(opts Options) *Manager {
	if opts.Window < 10*time.Millisecond {
		opts.Window = 10 * time.Millisecond
	}
	if opts.MaxBurstSize == 0 {
		opts.MaxBurstSize = 100
	}
	if opts.ShadowLogPath == "" {
		opts.ShadowLogPath = "logs/art-model-shadow.ndjson"
	}
	if opts.ShadowMaxBytes == 0 {
		opts.ShadowMaxBytes = 10 * 1024 * 1024
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	m := &Manager{
		opts:    opts,
		logf:    logf,
		buffers: map[key]*entry{},
		running: true,
	}
	if opts.ShadowEnabled {
		m.shadowLogger = NewShadowLogger(opts.ShadowLogPath, opts.ShadowMaxBytes)
	}
	return m
}

// IngestEvent mirrors ingest_event: chat in a channel from a known
// nick buffers; everything else emits immediately.
func (m *Manager) IngestEvent(ev *irc.Event) {
	if !m.opts.Enabled {
		m.opts.Emit([]*irc.Event{ev})
		return
	}
	evType := strings.ToLower(ev.Type)
	if (evType != "privmsg" && evType != "notice" && evType != "action") ||
		ev.Channel == "" || ev.Nick == "" {
		m.opts.Emit([]*irc.Event{ev})
		return
	}

	k := key{ev.Channel, ev.Nick}
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		m.opts.Emit([]*irc.Event{ev})
		return
	}
	e := m.buffers[k]
	if e == nil {
		e = &entry{channel: ev.Channel, nick: ev.Nick}
		m.buffers[k] = e
	}
	e.events = append(e.events, ev)

	if len(e.events) >= m.opts.MaxBurstSize {
		if e.timer != nil {
			e.timer.Stop()
		}
		delete(m.buffers, k)
		m.mu.Unlock()
		go m.evaluateAndEmit(e)
		return
	}

	if e.timer != nil {
		e.timer.Stop()
	}
	e.gen++
	gen := e.gen
	e.timer = time.AfterFunc(m.opts.Window, func() { m.waitAndFlush(k, gen) })
	m.mu.Unlock()
}

func (m *Manager) waitAndFlush(k key, gen int) {
	m.mu.Lock()
	e := m.buffers[k]
	if e == nil || e.gen != gen {
		m.mu.Unlock()
		return // superseded by a newer message resetting the window
	}
	delete(m.buffers, k)
	m.mu.Unlock()
	m.evaluateAndEmit(e)
}

// recordShadow scores + logs beside the rules; never decides, and
// any failure disables scoring for the life of the process.
func (m *Manager) recordShadow(e *entry, lines []string, isArt bool, reason string, conf float64) {
	if !m.opts.ShadowEnabled {
		return
	}
	m.mu.Lock()
	failed := m.shadowFailed
	m.mu.Unlock()
	if failed {
		return
	}
	var score, threshold float64
	var err error
	if m.opts.ShadowScorer != nil {
		score, err = m.opts.ShadowScorer(lines)
		threshold = 0.5
		if m.opts.ShadowThreshold != nil {
			threshold = *m.opts.ShadowThreshold
		}
	} else {
		m.mu.Lock()
		if m.shadowModel == nil {
			m.shadowModel, err = LoadDefaultModel()
		}
		model := m.shadowModel
		m.mu.Unlock()
		if err == nil {
			score = model.Score(lines)
			threshold = model.Threshold
		}
	}
	if err == nil && m.shadowLogger != nil {
		err = m.shadowLogger.Write(ShadowRecord(
			e.channel, e.nick, CapArtLines(lines),
			isArt, reason, conf, score, threshold, 0,
		))
	}
	if err != nil {
		m.mu.Lock()
		m.shadowFailed = true
		m.mu.Unlock()
		m.logf("art model shadow scoring disabled after failure: %v", err)
	}
}

func (m *Manager) evaluateAndEmit(e *entry) {
	events := e.events
	if len(events) == 0 {
		return
	}
	lines := make([]string, len(events))
	for i, ev := range events {
		lines[i] = ev.Text
	}
	isArt, reason, conf := ClassifyBurst(lines)
	m.recordShadow(e, lines, isArt, reason, conf)

	switch {
	case isArt && len(events) >= 2:
		first := events[0]
		m.logf("Detected %s (%d lines, conf=%.2f) from %s in %s; collapsed into summary",
			reason, len(events), conf, e.nick, e.channel)
		prefix := ""
		if first.Prefix != nil {
			prefix = *first.Prefix
		}
		artIDs := make([]string, len(events))
		for i, ev := range events {
			artIDs[i] = ev.ID
		}
		summary := &irc.Event{
			ID:         fmt.Sprintf("art-%s-%d", first.ID, len(events)),
			TS:         first.TS,
			Type:       "privmsg",
			Channel:    e.channel,
			Nick:       e.nick,
			Target:     e.channel,
			Text:       fmt.Sprintf("[ansi art block: %d lines from %s]", len(events), e.nick),
			Prefix:     &prefix,
			IsArt:      true,
			BurstCount: len(events),
			ArtLines:   CapArtLines(lines),
			ArtIDs:     artIDs,
			ArtReason:  reason,
		}
		m.opts.Emit([]*irc.Event{summary})
	case isArt && len(events) == 1 && IsSingleLineArt(lines[0]):
		first := events[0]
		first.IsArt = true
		first.ArtReason = reason
		m.opts.Emit([]*irc.Event{first})
	default:
		m.opts.Emit(events)
	}
}

// FlushAll evaluates every pending burst immediately (shutdown).
// after it, the manager is stopped and events emit directly,
// exactly as python's _running flag does.
func (m *Manager) FlushAll() {
	m.mu.Lock()
	m.running = false
	entries := make([]*entry, 0, len(m.buffers))
	for _, e := range m.buffers {
		if e.timer != nil {
			e.timer.Stop()
		}
		entries = append(entries, e)
	}
	m.buffers = map[key]*entry{}
	m.mu.Unlock()
	for _, e := range entries {
		m.evaluateAndEmit(e)
	}
}
