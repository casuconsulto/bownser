// f10 start/stop wiring against a local fake irc server and fake
// api. never real irc, never the real api.
package daemon

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiclient"
)

type fakeIRCServer struct {
	ln     net.Listener
	mu     sync.Mutex
	lines  []string
	conns  []net.Conn
	notify chan string
}

func newFakeIRCServer(t *testing.T) *fakeIRCServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeIRCServer{ln: ln, notify: make(chan string, 256)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			fs.mu.Lock()
			fs.conns = append(fs.conns, conn)
			fs.mu.Unlock()
			go fs.handle(conn)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		fs.mu.Lock()
		defer fs.mu.Unlock()
		for _, c := range fs.conns {
			c.Close()
		}
	})
	return fs
}

func (fs *fakeIRCServer) handle(conn net.Conn) {
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		fs.mu.Lock()
		fs.lines = append(fs.lines, line)
		fs.mu.Unlock()
		fs.notify <- line
		if line == "CAP END" {
			fmt.Fprintf(conn, ":irc.mock 001 test_bouncer :Welcome\r\n")
		}
		if strings.HasPrefix(line, "JOIN ") {
			channel := strings.TrimPrefix(line, "JOIN ")
			fmt.Fprintf(conn, ":test_bouncer!u@h JOIN %s\r\n", channel)
			fmt.Fprintf(conn, ":irc.mock 353 test_bouncer = %s :@alice test_bouncer\r\n", channel)
			fmt.Fprintf(conn, ":irc.mock 366 test_bouncer %s :End of /NAMES list\r\n", channel)
		}
	}
}

func (fs *fakeIRCServer) port() int { return fs.ln.Addr().(*net.TCPAddr).Port }

func (fs *fakeIRCServer) got() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]string(nil), fs.lines...)
}

func (fs *fakeIRCServer) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		for _, l := range fs.got() {
			if l == want {
				return
			}
		}
		select {
		case <-fs.notify:
		case <-deadline:
			t.Fatalf("server never received %q; got %v", want, fs.got())
		}
	}
}

func (fs *fakeIRCServer) send(line string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, c := range fs.conns {
		fmt.Fprintf(c, "%s\r\n", line)
	}
}

func TestDaemonStartStopFullPipeline(t *testing.T) {
	fs := newFakeIRCServer(t)
	dir := t.TempDir()
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	cfg := testConfig(dir)
	cfg.IRCPort = fs.port()
	cfg.BurstDetectionEnabled = true
	cfg.BurstWindowSec = 5 // burst stays pending until shutdown flush
	d := New(Options{
		Config: cfg, API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
	})

	d.Start()
	fs.waitFor(t, "JOIN #test_chan")

	// inbound chat: buffered in burst, not yet ingested
	fs.send(":alice!u@h PRIVMSG #test_chan :hello from alice")
	waitUntil(t, "inbound handled", func() bool {
		// burst holds it; ndjson already has the raw line
		files, _ := filepath.Glob(dir + "/irc-*.ndjson")
		if len(files) == 0 {
			return false
		}
		data, err := os.ReadFile(files[0])
		return err == nil && strings.Contains(string(data), "hello from alice")
	})

	// outbound via outbox
	outboxAPI.mu.Lock()
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "out-1", Channel: "#test_chan", Text: "hi alice", Kind: "message"},
	}
	outboxAPI.mu.Unlock()
	fs.waitFor(t, "PRIVMSG #test_chan :hi alice")
	waitUntil(t, "ack", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return len(api.acks) >= 1
	})

	// graceful shutdown: burst flushed, final ingest, polite QUIT
	d.Stop()
	fs.waitFor(t, "QUIT :Bouncer disconnecting")

	api.mu.Lock()
	var texts []string
	usersSeen := false
	for i, batch := range api.batches {
		for _, e := range batch {
			texts = append(texts, e.Text)
		}
		if api.usersCalls[i] != nil {
			usersSeen = true
		}
	}
	api.mu.Unlock()
	if !contains(texts, "hello from alice") {
		t.Fatalf("burst-pending message lost on shutdown; ingested %q", texts)
	}
	if !contains(texts, "hi alice") {
		t.Fatalf("echo lost; ingested %q", texts)
	}
	if !usersSeen {
		t.Fatal("users snapshot never ingested")
	}
	if d.Running() {
		t.Fatal("daemon still running after stop")
	}
	// stop is idempotent
	d.Stop()
}

func TestDaemonStopWithoutStart(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	d.Stop() // must not hang or panic
	if d.Running() {
		t.Fatal("running")
	}
}

func TestDaemonReconnectClearsUsers(t *testing.T) {
	// supervisor attempt start clears membership + marks dirty so
	// the empty snapshot overwrites the stale list (python)
	d, api, _ := newTestDaemon(t)
	d.HandleEvent(ev("id-j", 100, "join", "#test_chan", "alice", ""))
	d.FlushIngest()
	if len(api.usersCalls) != 1 || len(api.usersCalls[0]["#test_chan"]) != 1 {
		t.Fatalf("users before = %v", api.usersCalls)
	}
	d.onAttemptStart()
	d.FlushIngest()
	if len(api.usersCalls) != 2 {
		t.Fatalf("calls = %d", len(api.usersCalls))
	}
	users := api.usersCalls[1]
	if users == nil {
		t.Fatal("no snapshot after clear")
	}
	if list, ok := users["#test_chan"]; !ok || len(list) != 0 {
		t.Fatalf("cleared snapshot = %v, want empty tombstone", users)
	}
}
