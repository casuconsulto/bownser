// package archive is f9: daily ndjson cold log plus the optional
// drive flush, ported from bouncer/archiver.py. the archive query
// service (f9b) stays python for now, per spec lean.
package archive

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/casuconsulto/bownser/go/internal/irc"
)

type Options struct {
	Logf func(format string, args ...any)
	Now  func() time.Time // test seam; default time.Now
}

// NdjsonLogger appends events to logs/irc-YYYY-MM-DD.ndjson (utc),
// flush+fsync per batch: the ndjson is the archive source of
// truth, a crash must not take buffered convo with it. failures
// log, never block the pipeline.
type NdjsonLogger struct {
	logDir string
	logf   func(format string, args ...any)
	now    func() time.Time
	mu     sync.Mutex
}

func NewNdjsonLogger(logDir string, opts Options) *NdjsonLogger {
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		logf("Failed to create log dir %s: %v", logDir, err)
	}
	return &NdjsonLogger{logDir: logDir, logf: logf, now: now}
}

func (l *NdjsonLogger) dailyPath() string {
	date := l.now().UTC().Format("2006-01-02")
	return filepath.Join(l.logDir, "irc-"+date+".ndjson")
}

func marshalEvent(ev *irc.Event) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // python ensure_ascii=False shape
	if err := enc.Encode(ev); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func (l *NdjsonLogger) LogEvent(ev *irc.Event) {
	l.LogEvents([]*irc.Event{ev})
}

func (l *NdjsonLogger) LogEvents(events []*irc.Event) {
	if len(events) == 0 {
		return
	}
	lines := make([][]byte, 0, len(events))
	for _, ev := range events {
		line, err := marshalEvent(ev)
		if err != nil {
			l.logf("Failed to marshal event %s for NDJSON: %v", ev.ID, err)
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return
	}
	path := l.dailyPath()
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		l.logf("Failed to write NDJSON log to %s: %v", path, err)
		return
	}
	defer f.Close()
	for _, line := range lines {
		if _, err := f.Write(append(line, '\n')); err != nil {
			l.logf("Failed to write NDJSON log to %s: %v", path, err)
			return
		}
	}
	if err := f.Sync(); err != nil {
		l.logf("Failed to fsync NDJSON log %s: %v", path, err)
	}
}

// DriveOptions mirrors DriveArchiver.__init__.
type DriveOptions struct {
	LogDir            string
	FlushInterval     time.Duration
	FolderID          string
	ServiceAccountKey string
	// Uploader performs one file upload. nil = the python live
	// behavior without google-api-python-client installed (the
	// daemon is stdlib-only): warn, skip, marker still touched,
	// local ndjson preserved. a real drive uploader is a labeled
	// deferral, not silently claimed.
	Uploader func(path string) error
	Logf     func(format string, args ...any)
	Now      func() time.Time
}

// DriveArchiver flushes completed days' logs on an interval.
type DriveArchiver struct {
	opts    DriveOptions
	logf    func(format string, args ...any)
	mu      sync.Mutex
	running bool
	done    chan struct{}
	stopped chan struct{}
}

func NewDriveArchiver(opts DriveOptions) *DriveArchiver {
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &DriveArchiver{
		opts:    opts,
		logf:    logf,
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

func (a *DriveArchiver) Start() {
	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return
	}
	a.running = true
	a.mu.Unlock()
	go a.loop()
	a.logf("DriveArchiver started (interval: %ds, folder: %s)",
		int(a.opts.FlushInterval.Seconds()), a.opts.FolderID)
}

func (a *DriveArchiver) Stop() {
	a.mu.Lock()
	if !a.running {
		a.mu.Unlock()
		return
	}
	a.running = false
	a.mu.Unlock()
	close(a.done)
	<-a.stopped
	a.logf("DriveArchiver stopped")
}

func (a *DriveArchiver) Running() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

func (a *DriveArchiver) loop() {
	defer close(a.stopped)
	for {
		timer := time.NewTimer(a.opts.FlushInterval)
		select {
		case <-a.done:
			timer.Stop()
			return
		case <-timer.C:
			a.FlushOnce()
		}
	}
}

// FlushOnce is _run_flush: previous days' files without an
// .uploaded marker get uploaded and marked.
func (a *DriveArchiver) FlushOnce() {
	today := "irc-" + a.opts.Now().UTC().Format("2006-01-02") + ".ndjson"
	files, err := filepath.Glob(filepath.Join(a.opts.LogDir, "irc-*.ndjson"))
	if err != nil {
		a.logf("Error during scheduled Drive archival: %v", err)
		return
	}
	var candidates []string
	for _, file := range files {
		if filepath.Base(file) == today {
			continue
		}
		marker := strings.TrimSuffix(file, ".ndjson") + ".uploaded"
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			candidates = append(candidates, file)
		}
	}
	if len(candidates) == 0 {
		return
	}
	for _, file := range candidates {
		if err := a.upload(file); err != nil {
			a.logf("Failed uploading %s to Google Drive: %v", filepath.Base(file), err)
			continue
		}
		marker := strings.TrimSuffix(file, ".ndjson") + ".uploaded"
		if f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			f.Close()
		}
		a.logf("Archived %s to Google Drive successfully", filepath.Base(file))
	}
}

func (a *DriveArchiver) upload(path string) error {
	a.logf("Cold archive upload initiated for %s (folder: %s)", path, a.opts.FolderID)
	if a.opts.Uploader != nil {
		return a.opts.Uploader(path)
	}
	if a.opts.ServiceAccountKey == "" {
		a.logf("No service account key configured for Drive upload")
		return nil
	}
	// python reaches for google-api-python-client here; it is not
	// installed in the stdlib-only daemon, so live behavior is
	// this warning + preserved local log. same here until a real
	// uploader is built and verified.
	a.logf("google-api-python-client not installed; skipping Google Drive API upload for %s. "+
		"Local NDJSON log is preserved at %s.", filepath.Base(path), path)
	return nil
}
