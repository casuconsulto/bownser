package daemon

// split-mode integration: brain daemon attached to a real
// holder + fake irc server. brain stop/start keeps one irc
// connection; buffered privmsg replays into the new brain.

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/holder"
	"github.com/casuconsulto/bownser/go/internal/irc"
)

type splitFakeIRC struct {
	ln     net.Listener
	mu     sync.Mutex
	lines  []string
	conns  int
	conn   net.Conn
	joined chan struct{}
	once   sync.Once
}

func (f *splitFakeIRC) serve(conn net.Conn) {
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		f.lines = append(f.lines, line)
		f.mu.Unlock()
		switch {
		case strings.HasPrefix(line, "USER "):
			fmt.Fprintf(conn, ":irc.mock 001 oz :welcome\r\n")
		case strings.HasPrefix(line, "JOIN "):
			ch := strings.TrimSpace(strings.TrimPrefix(line, "JOIN "))
			fmt.Fprintf(conn, ":oz!oz@host JOIN %s\r\n", ch)
			fmt.Fprintf(conn, ":irc.mock 353 oz = %s :oz alice\r\n", ch)
			fmt.Fprintf(conn, ":irc.mock 366 oz %s :End of /NAMES list\r\n", ch)
			f.once.Do(func() { close(f.joined) })
		case strings.HasPrefix(line, "NAMES "):
			ch := strings.TrimSpace(strings.TrimPrefix(line, "NAMES "))
			fmt.Fprintf(conn, ":irc.mock 353 oz = %s :oz alice bob\r\n", ch)
			fmt.Fprintf(conn, ":irc.mock 366 oz %s :End of /NAMES list\r\n", ch)
		case strings.HasPrefix(line, "TOPIC "):
			ch := strings.TrimSpace(strings.TrimPrefix(line, "TOPIC "))
			fmt.Fprintf(conn, ":irc.mock 332 oz %s :the topic\r\n", ch)
		}
	}
}

func (f *splitFakeIRC) send(line string) {
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	fmt.Fprintf(conn, "%s\r\n", line)
}

func (f *splitFakeIRC) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, l := range f.lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func TestSplitBrainRestartKeepsIRC(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ircd := &splitFakeIRC{ln: ln, joined: make(chan struct{})}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			ircd.mu.Lock()
			ircd.conns++
			ircd.conn = conn
			ircd.mu.Unlock()
			go ircd.serve(conn)
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	dir := t.TempDir()
	sock := filepath.Join(dir, "holder.sock")
	plain := false
	users := []config.UserConfig{{
		Name: "oz", Admin: true, KVBridge: true,
		Servers: []config.ServerConfig{{
			Name: "ircd.chat", Host: "127.0.0.1", Port: port, TLS: &plain,
			Nick: "oz", User: "oz", Realname: "oz", StrictNick: &plain,
			LogDir: dir, Channels: []string{"#casuconsulto"},
		}},
	}}
	holderCfg := config.Config{
		IRCSendDelayMS: 1, HolderBuffer: 100, HolderSocket: sock, Users: users,
	}
	h := holder.New(holderCfg, "test", func(string, ...any) {})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.Serve(ctx, sock) }()
	select {
	case <-ircd.joined:
	case <-time.After(5 * time.Second):
		t.Fatal("holder never joined")
	}

	brain := func() *Daemon {
		d, _, _ := daemonInDir(t, dir, func(cfg *config.Config) {
			cfg.HolderSocket = sock
			cfg.Users = users
			cfg.IRCSendDelayMS = 1
		})
		d.Start()
		return d
	}
	waitUsers := func(d *Daemon, want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			for _, c := range d.ConversationsFor("oz") {
				if c.Channel == "#casuconsulto" && c.Users == want && c.Topic == "the topic" {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("conversations never reached users=%d topic: %+v", want, d.ConversationsFor("oz"))
	}

	d1 := brain()
	waitUsers(d1, 3) // oz alice bob via refresh NAMES
	if !d1.StatusFor("oz").Connected {
		t.Fatal("brain1 status not connected")
	}
	d1.Stop()
	time.Sleep(100 * time.Millisecond)

	// brain down: message buffers holder-side, no QUIT
	ircd.send(":alice!a@host PRIVMSG #casuconsulto :buffered hello")
	ircd.send("PING :tok")
	deadline := time.Now().Add(3 * time.Second)
	for ircd.count("PONG") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ircd.count("PONG") == 0 {
		t.Fatal("no PONG while brain down")
	}
	if n := ircd.count("QUIT"); n != 0 {
		t.Fatalf("QUIT sent %d times on brain stop", n)
	}

	d2 := brain()
	defer d2.Stop()
	waitUsers(d2, 3)
	// buffered message replayed into recent ring
	deadline = time.Now().Add(5 * time.Second)
	found := false
	for time.Now().Before(deadline) && !found {
		if v, ok := d2.Recent("irc:oz:ircd.chat:#casuconsulto", 50); ok {
			if evs, isEvs := v.([]*irc.Event); isEvs {
				for _, ev := range evs {
					if ev.Text == "buffered hello" {
						found = true
					}
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !found {
		t.Fatal("buffered privmsg not replayed into brain2")
	}
	ircd.mu.Lock()
	conns := ircd.conns
	ircd.mu.Unlock()
	if conns != 1 {
		t.Fatalf("irc connections = %d, want 1 across brain restart", conns)
	}
	if n := ircd.count("JOIN "); n != 1 {
		t.Fatalf("JOIN sent %d times, want 1", n)
	}
}
