// f9 archive, translated from tests/test_archiver.py plus drive
// candidate/marker semantics from bouncer/archiver.py.
package archive

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/irc"
)

func TestNdjsonLogger(t *testing.T) {
	dir := t.TempDir()
	logger := NewNdjsonLogger(dir, Options{Logf: func(string, ...any) {}})
	logger.LogEvent(&irc.Event{ID: "1", TS: 1732800000.0, Type: "privmsg", Text: "hello"})
	logger.LogEvents([]*irc.Event{{ID: "2", TS: 1732800001.0, Type: "join"}})

	files, err := filepath.Glob(filepath.Join(dir, "irc-*.ndjson"))
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %v err %v", files, err)
	}
	// daily naming is utc today
	want := "irc-" + time.Now().UTC().Format("2006-01-02") + ".ndjson"
	if filepath.Base(files[0]) != want {
		t.Fatalf("file = %s, want %s", files[0], want)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	var first, second map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if first["id"] != "1" || second["id"] != "2" {
		t.Fatalf("ids %v %v", first["id"], second["id"])
	}
	// python shape: flat fields always present
	for _, key := range []string{"id", "ts", "type", "channel", "nick", "target", "text"} {
		if _, ok := first[key]; !ok {
			t.Fatalf("missing key %s in %s", key, lines[0])
		}
	}
}

func TestNdjsonVerbatimUnicodeAndArtFields(t *testing.T) {
	dir := t.TempDir()
	logger := NewNdjsonLogger(dir, Options{Logf: func(string, ...any) {}})
	prefix := "@"
	logger.LogEvent(&irc.Event{
		ID: "art-1-2", TS: 1000, Type: "privmsg", Channel: "#c",
		Nick: "bot", Target: "#c", Text: "[ansi art block: 2 lines from bot]",
		Prefix: &prefix, IsArt: true, BurstCount: 2,
		ArtLines: []string{"\x0304,01  ██████╗  ", "a<b>&c"},
		ArtIDs:   []string{"x", "y"}, ArtReason: "block_art",
	})
	files, _ := filepath.Glob(filepath.Join(dir, "irc-*.ndjson"))
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	line := string(data)
	// ensure_ascii=False + no html escaping: art rides verbatim
	if !strings.Contains(line, "██████╗") || !strings.Contains(line, "a<b>&c") {
		t.Fatalf("line = %s", line)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["is_art"] != true || rec["burst_count"] != 2.0 || rec["art_reason"] != "block_art" {
		t.Fatalf("rec = %v", rec)
	}
	if ids, _ := rec["art_ids"].([]any); len(ids) != 2 {
		t.Fatalf("art_ids = %v", rec["art_ids"])
	}
}

func TestNdjsonDailyRolloverByUTCDate(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 13, 23, 59, 0, 0, time.UTC)
	logger := NewNdjsonLogger(dir, Options{
		Logf: func(string, ...any) {},
		Now:  func() time.Time { return now },
	})
	logger.LogEvent(&irc.Event{ID: "a", Type: "privmsg"})
	now = time.Date(2026, 12, 14, 0, 1, 0, 0, time.UTC)
	logger.LogEvent(&irc.Event{ID: "b", Type: "privmsg"})
	for _, name := range []string{"irc-2026-12-13.ndjson", "irc-2026-12-14.ndjson"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s missing: %v", name, err)
		}
	}
}

func TestNdjsonEmptyBatchNoFile(t *testing.T) {
	dir := t.TempDir()
	logger := NewNdjsonLogger(dir, Options{Logf: func(string, ...any) {}})
	logger.LogEvents(nil)
	files, _ := filepath.Glob(filepath.Join(dir, "irc-*.ndjson"))
	if len(files) != 0 {
		t.Fatalf("files = %v", files)
	}
}

func TestDriveArchiverStartStop(t *testing.T) {
	dir := t.TempDir()
	archiver := NewDriveArchiver(DriveOptions{
		LogDir: dir, FlushInterval: time.Second,
		FolderID: "test-folder", Logf: func(string, ...any) {},
	})
	archiver.Start()
	archiver.Stop()
	if archiver.Running() {
		t.Fatal("still running after stop")
	}
}

func TestDriveFlushCandidatesAndMarkers(t *testing.T) {
	dir := t.TempDir()
	today := time.Now().UTC().Format("2006-01-02")
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	older := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02")
	for _, name := range []string{
		"irc-" + today + ".ndjson",
		"irc-" + yesterday + ".ndjson",
		"irc-" + older + ".ndjson",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// older already uploaded
	if err := os.WriteFile(filepath.Join(dir, "irc-"+older+".uploaded"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	var uploaded []string
	archiver := NewDriveArchiver(DriveOptions{
		LogDir: dir, FlushInterval: time.Hour, FolderID: "folder",
		ServiceAccountKey: "key.json",
		Uploader: func(path string) error {
			uploaded = append(uploaded, filepath.Base(path))
			return nil
		},
		Logf: func(string, ...any) {},
	})
	archiver.FlushOnce()
	if len(uploaded) != 1 || uploaded[0] != "irc-"+yesterday+".ndjson" {
		t.Fatalf("uploaded = %v", uploaded)
	}
	if _, err := os.Stat(filepath.Join(dir, "irc-"+yesterday+".uploaded")); err != nil {
		t.Fatalf("marker missing: %v", err)
	}
	// second flush: nothing new
	archiver.FlushOnce()
	if len(uploaded) != 1 {
		t.Fatalf("re-uploaded: %v", uploaded)
	}
}

func TestDriveFlushUploadErrorNoMarker(t *testing.T) {
	dir := t.TempDir()
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	name := "irc-" + yesterday + ".ndjson"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	archiver := NewDriveArchiver(DriveOptions{
		LogDir: dir, FlushInterval: time.Hour,
		Uploader: func(path string) error { return errors.New("drive down") },
		Logf:     func(string, ...any) {},
	})
	archiver.FlushOnce()
	if _, err := os.Stat(filepath.Join(dir, "irc-"+yesterday+".uploaded")); !os.IsNotExist(err) {
		t.Fatal("marker touched despite upload error")
	}
}

func TestDriveDefaultUploaderMarksLikePythonWithoutGoogleLibs(t *testing.T) {
	// python: google client absent (stdlib-only daemon) or no key
	// -> warning, return, marker still touched. the go port keeps
	// that observable behavior until a real uploader lands; the
	// ndjson itself is never deleted either way.
	dir := t.TempDir()
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	name := "irc-" + yesterday + ".ndjson"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	archiver := NewDriveArchiver(DriveOptions{
		LogDir: dir, FlushInterval: time.Hour, FolderID: "folder",
		Logf: func(string, ...any) {},
	})
	archiver.FlushOnce()
	if _, err := os.Stat(filepath.Join(dir, "irc-"+yesterday+".uploaded")); err != nil {
		t.Fatalf("marker missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
		t.Fatal("ndjson deleted")
	}
}
