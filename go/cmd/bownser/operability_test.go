package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// python main.py format: "%(asctime)s [%(levelname)s] %(name)s: %(message)s"
// datefmt "%Y-%m-%d %H:%M:%S"
func TestLogLineFormatPythonShape(t *testing.T) {
	var buf bytes.Buffer
	w := &logLineWriter{w: &buf, name: "bouncer.main", level: "INFO",
		now: func() time.Time { return time.Date(2026, 12, 13, 18, 57, 18, 0, time.Local) }}
	if _, err := w.Write([]byte("Initializing irc-bouncer...\n")); err != nil {
		t.Fatal(err)
	}
	want := "2026-12-13 18:57:18 [INFO] bouncer.main: Initializing irc-bouncer...\n"
	if buf.String() != want {
		t.Errorf("got %q want %q", buf.String(), want)
	}
}

func TestSetupLoggingWritesStderrAndFile(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "logs", "bouncer-daemon.log")
	var stderr bytes.Buffer
	closeFn, err := setupLogging(false, logFile, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	logInfof("hello %s", "world")
	closeFn()
	pat := regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} \[INFO\] bouncer\.main: hello world\n$`)
	if !pat.MatchString(stderr.String()) {
		t.Errorf("stderr %q", stderr.String())
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if !pat.MatchString(string(data)) {
		t.Errorf("file %q", string(data))
	}
}

func TestVerboseGatesDebug(t *testing.T) {
	var buf bytes.Buffer
	closeFn, err := setupLogging(false, "", &buf)
	if err != nil {
		t.Fatal(err)
	}
	logDebugf("quiet")
	closeFn()
	if strings.Contains(buf.String(), "quiet") {
		t.Errorf("debug emitted without verbose: %q", buf.String())
	}
	buf.Reset()
	closeFn, err = setupLogging(true, "", &buf)
	if err != nil {
		t.Fatal(err)
	}
	logDebugf("loud")
	closeFn()
	if !strings.Contains(buf.String(), "[DEBUG] bouncer.main: loud") {
		t.Errorf("debug missing with verbose: %q", buf.String())
	}
}

func TestPidFileParity(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "irc-bouncer.pid")
	// fresh: writes own pid, ok
	ok, err := checkAndWritePid(pidFile)
	if err != nil || !ok {
		t.Fatalf("fresh: ok=%v err=%v", ok, err)
	}
	data, _ := os.ReadFile(pidFile)
	if strings.TrimSpace(string(data)) != strconv.Itoa(os.Getpid()) {
		t.Errorf("pid file %q", string(data))
	}
	// alive pid (ourselves): not ok, python exits 0
	ok, err = checkAndWritePid(pidFile)
	if err != nil || ok {
		t.Fatalf("alive: ok=%v err=%v", ok, err)
	}
	// recycled pid (alive, not bownser — pid 1): overwritten, ok.
	// regression: ec2 restart 2027-01-01, stale pidfile pid reused
	// by unrelated process blocked brain start for 1h49m.
	if err := os.WriteFile(pidFile, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, err = checkAndWritePid(pidFile)
	if err != nil || !ok {
		t.Fatalf("recycled: ok=%v err=%v", ok, err)
	}
	// stale pid: overwritten, ok
	if err := os.WriteFile(pidFile, []byte("999999"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, err = checkAndWritePid(pidFile)
	if err != nil || !ok {
		t.Fatalf("stale: ok=%v err=%v", ok, err)
	}
	// garbage: overwritten, ok
	if err := os.WriteFile(pidFile, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, err = checkAndWritePid(pidFile)
	if err != nil || !ok {
		t.Fatalf("garbage: ok=%v err=%v", ok, err)
	}
	removePid(pidFile)
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Errorf("pid file not removed: %v", err)
	}
}

func TestVersionString(t *testing.T) {
	if v := versionString(); !strings.HasPrefix(v, "bownser ") || len(v) <= len("bownser ") {
		t.Errorf("version %q", v)
	}
}
