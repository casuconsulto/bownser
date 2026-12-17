package statestore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestStoreGetNeverWritten(t *testing.T) {
	s := New(t.TempDir(), "oz")
	rec, err := s.Get("oz")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Rev != 0 || rec.Doc != nil {
		t.Errorf("never-written = %+v, want rev 0 nil doc", rec)
	}
	// constructing/getting must not create the state dir
	if _, err := os.Stat(filepath.Join(s.Dir, "oz")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state dir created on read: %v", err)
	}
}

func TestStorePutRevCheckedAndPersisted(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, "oz")
	rec, err := s.Put("oz", 0, json.RawMessage(validDoc), "la.irc")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Rev != 1 || rec.Client != "la.irc" || rec.UpdatedAt == "" {
		t.Errorf("first write = %+v", rec)
	}
	// legacy id normalized in the stored doc
	if !strings.Contains(string(rec.Doc), "irc:oz:ircd.chat:#alpha") {
		t.Errorf("stored doc not normalized: %s", rec.Doc)
	}
	// stale base_rev conflicts and carries the server record
	_, err = s.Put("oz", 0, json.RawMessage(validDoc), "hardchats-web")
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("stale write err = %v, want ConflictError", err)
	}
	if conflict.Current.Rev != 1 || conflict.Current.Doc == nil {
		t.Errorf("conflict current = %+v", conflict.Current)
	}
	// invalid doc at the current rev: validation error, no rev bump
	bad := strings.Replace(validDoc, `"v": 1`, `"v": 9`, 1)
	if _, err := s.Put("oz", 1, json.RawMessage(bad), "la.irc"); err == nil {
		t.Fatal("invalid doc accepted")
	}
	if rec, _ := s.Get("oz"); rec.Rev != 1 {
		t.Errorf("rev moved on rejected write: %d", rec.Rev)
	}
	// second write at the right base
	if rec, err := s.Put("oz", 1, json.RawMessage(validDoc), "hardchats-web"); err != nil || rec.Rev != 2 {
		t.Errorf("second write = %+v, %v", rec, err)
	}
	// per-user isolation
	if rec, _ := s.Get("tacitus"); rec.Rev != 0 || rec.Doc != nil {
		t.Errorf("tacitus sees oz doc: %+v", rec)
	}
	// file shape + perms, and a fresh store reads it back
	path := filepath.Join(dir, "oz", "layout.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("layout.json perms %v, want 0600", info.Mode().Perm())
	}
	fresh := New(dir, "oz")
	rec, err = fresh.Get("oz")
	if err != nil || rec.Rev != 2 || rec.Client != "hardchats-web" {
		t.Errorf("fresh store read = %+v, %v", rec, err)
	}
}

func TestStoreCorruptFileRefusedNotReset(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "oz"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "oz", "layout.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(dir, "oz")
	if _, err := s.Get("oz"); err == nil {
		t.Fatal("corrupt file read as empty")
	}
	if _, err := s.Put("oz", 0, json.RawMessage(validDoc), "la.irc"); err == nil {
		t.Fatal("corrupt file overwritten")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "{not json" {
		t.Errorf("corrupt file was modified: %s", data)
	}
}

func TestStoreBadUserName(t *testing.T) {
	s := New(t.TempDir(), "oz")
	for _, user := range []string{"../oz", "oz/evil", "", "OZ", "machine/x"} {
		if _, err := s.Get(user); err == nil {
			t.Errorf("Get(%q) accepted", user)
		}
		if _, err := s.Put(user, 0, json.RawMessage(validDoc), "x"); err == nil {
			t.Errorf("Put(%q) accepted", user)
		}
	}
}

func TestStoreConcurrentPutsOneWins(t *testing.T) {
	s := New(t.TempDir(), "oz")
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Put("oz", 0, json.RawMessage(validDoc), "la.irc")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for err := range results {
		var conflict *ConflictError
		switch {
		case err == nil:
			wins++
		case errors.As(err, &conflict):
			conflicts++
		default:
			t.Errorf("unexpected error %v", err)
		}
	}
	if wins != 1 || conflicts != 7 {
		t.Errorf("wins=%d conflicts=%d, want 1/7", wins, conflicts)
	}
}
