package main

// f11 operability: logging + pid file parity with python main.py.
//
// python setup_logging: format "%(asctime)s [%(levelname)s]
// %(name)s: %(message)s", datefmt "%Y-%m-%d %H:%M:%S", handlers
// stderr + FileHandler(logs/bouncer-daemon.log), level DEBUG if
// verbose else INFO. go packages log via log.Printf-shaped Logf
// hooks with python's messages; here the standard logger's output
// is wrapped so every line lands in that same shape, name
// bouncer.main (per-package logger names are the one labeled
// format divergence: python names bouncer.daemon/irc/etc, go
// lines all carry bouncer.main until packages grow named loggers).
// journal reads stderr, same as python under systemd.

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type logLineWriter struct {
	w     io.Writer
	name  string
	level string
	now   func() time.Time
	mu    sync.Mutex
}

func (l *logLineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now
	if l.now != nil {
		now = l.now
	}
	ts := now().Format("2006-01-02 15:04:05")
	for _, line := range strings.SplitAfter(string(p), "\n") {
		if line == "" {
			continue
		}
		if _, err := fmt.Fprintf(l.w, "%s [%s] %s: %s", ts, l.level, l.name, line); err != nil {
			return len(p), err
		}
		if !strings.HasSuffix(line, "\n") {
			fmt.Fprintln(l.w)
		}
	}
	return len(p), nil
}

var verboseLogging bool
var debugWriter io.Writer

// setupLogging mirrors python: stderr + optional log file
// (parent dirs created), verbose enables debug. empty logFile
// disables the file handler (python: log_file falsy).
func setupLogging(verbose bool, logFile string, stderr io.Writer) (func(), error) {
	verboseLogging = verbose
	writers := []io.Writer{stderr}
	var f *os.File
	if logFile != "" {
		if err := os.MkdirAll(filepath.Dir(filepath.Clean(logFile)), 0o755); err != nil {
			return nil, err
		}
		var err error
		f, err = os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, err
		}
		writers = append(writers, f)
	}
	multi := io.MultiWriter(writers...)
	out := &logLineWriter{w: multi, name: "bouncer.main", level: "INFO"}
	debugWriter = &logLineWriter{w: multi, name: "bouncer.main", level: "DEBUG"}
	log.SetFlags(0)
	log.SetOutput(out)
	return func() {
		if f != nil {
			f.Close()
		}
	}, nil
}

func logInfof(format string, args ...any) { log.Printf(format, args...) }

func logDebugf(format string, args ...any) {
	if !verboseLogging || debugWriter == nil {
		return
	}
	fmt.Fprintln(debugWriter, fmt.Sprintf(format, args...))
}

// pidIsBownserBrain reports whether a live pid is actually a
// bownser brain. pid numbers recycle across reboots: 2027-01-01
// ec2 restart left a stale pidfile naming a pid since reused by
// an unrelated bun process, and the brain refused to start for
// 1h49m. alive is not identity. /proc cmdline is the check on
// linux; where /proc is absent, fall back to alive-only.
func pidIsBownserBrain(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		if _, statErr := os.Stat("/proc"); statErr != nil {
			return true // no /proc: caller already proved alive
		}
		return false // /proc exists but pid gone/unreadable
	}
	args := strings.FieldsFunc(string(data), func(r rune) bool { return r == 0 })
	for i, a := range args {
		base := filepath.Base(a)
		if strings.HasPrefix(base, "bownser") {
			// holder is a sibling process, never the brain
			for _, rest := range args[i+1:] {
				if rest == "holder" {
					return false
				}
			}
			return true
		}
	}
	return false
}

// checkAndWritePid mirrors python check_and_write_pid: alive
// bownser pid in file -> (false, nil) and caller warns + exits 0;
// stale, garbage, or recycled-by-another-process -> overwritten
// with own pid; write failure is a warning in python, returned
// here as err with ok=true so caller logs it and continues, same
// net behavior.
func checkAndWritePid(pidFile string) (bool, error) {
	if data, err := os.ReadFile(pidFile); err == nil {
		if old, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && old > 0 {
			if proc, err := os.FindProcess(old); err == nil {
				if err := proc.Signal(syscall.Signal(0)); err == nil && pidIsBownserBrain(old) {
					return false, nil
				}
			}
		}
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return true, err
	}
	return true, nil
}

func removePid(pidFile string) { os.Remove(pidFile) }
