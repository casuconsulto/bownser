package holder

// proof: brain restart does not drop irc. fake irc server +
// holder + brain stub over a temp unix socket.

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
)

type fakeIRC struct {
	ln     net.Listener
	mu     sync.Mutex
	lines  []string
	conns  int
	conn   net.Conn
	joined chan struct{}
	once   sync.Once
}

func newFakeIRC(t *testing.T) *fakeIRC {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIRC{ln: ln, joined: make(chan struct{})}
	go f.accept()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeIRC) accept() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns++
		f.conn = conn
		f.mu.Unlock()
		go f.serve(conn)
	}
}

func (f *fakeIRC) serve(conn net.Conn) {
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

func (f *fakeIRC) send(line string) {
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	fmt.Fprintf(conn, "%s\r\n", line)
}

func (f *fakeIRC) count(prefix string) int {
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

func (f *fakeIRC) connCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conns
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestBrainRestartKeepsIRC(t *testing.T) {
	ircd := newFakeIRC(t)
	port := ircd.ln.Addr().(*net.TCPAddr).Port
	cfg := config.Config{
		IRCSendDelayMS: 1,
		HolderBuffer:   100,
		Users: []config.UserConfig{{
			Name: "oz", Admin: true,
			Servers: []config.ServerConfig{{
				Name: "ircd.chat", Host: "127.0.0.1", Port: port,
				Nick: "oz", User: "oz", Realname: "oz",
				Channels: []string{"#casuconsulto"},
			}},
		}},
	}
	// tls default: server entry tls unset = true; force plain
	plain := false
	cfg.Users[0].Servers[0].TLS = &plain
	h := New(cfg, "test", t.Logf)
	sock := filepath.Join(t.TempDir(), "holder.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.Serve(ctx, sock) }()

	select {
	case <-ircd.joined:
	case <-time.After(5 * time.Second):
		t.Fatal("holder never joined")
	}

	// brain 1 attaches, receives live line, acks it, detaches
	var mu sync.Mutex
	var got1 []Frame
	link1, err := Dial(ctx, sock, "brain1", nil, func(f Frame) {
		mu.Lock()
		got1 = append(got1, f)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(link1.Hello.Sessions) != 1 || !link1.Hello.Sessions[0].Connected {
		t.Fatalf("hello sessions %+v", link1.Hello.Sessions)
	}
	ircd.send(":alice!a@host PRIVMSG #casuconsulto :before restart")
	waitFor(t, "live line to brain1", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range got1 {
			if f.Type == "line" && strings.Contains(f.Raw, "before restart") {
				return true
			}
		}
		return false
	})
	var acked uint64
	mu.Lock()
	for _, f := range got1 {
		if f.Seq > acked {
			acked = f.Seq
		}
	}
	mu.Unlock()
	link1.Ack("oz", "ircd.chat", acked)
	time.Sleep(50 * time.Millisecond)
	link1.Close()
	time.Sleep(50 * time.Millisecond)

	// brain down: privmsg + ping arrive; holder must pong and buffer
	ircd.send(":alice!a@host PRIVMSG #casuconsulto :while brain down")
	ircd.send("PING :token123")
	waitFor(t, "PONG while brain down", func() bool {
		return ircd.count("PONG") >= 1
	})
	time.Sleep(50 * time.Millisecond)
	if n := ircd.connCount(); n != 1 {
		t.Fatalf("irc connections = %d, want 1", n)
	}
	if n := ircd.count("QUIT"); n != 0 {
		t.Fatalf("QUIT sent %d times", n)
	}

	// brain 2 attaches with watermark: buffered line replays once
	var got2 []Frame
	link2, err := Dial(ctx, sock, "brain2",
		map[string]uint64{"oz@ircd.chat": acked}, func(f Frame) {
			mu.Lock()
			got2 = append(got2, f)
			mu.Unlock()
		})
	if err != nil {
		t.Fatal(err)
	}
	defer link2.Close()
	waitFor(t, "replayed line", func() bool {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, f := range got2 {
			if strings.Contains(f.Raw, "while brain down") {
				n++
				if f.TSRecv == 0 {
					t.Error("replayed line missing ts_recv")
				}
			}
			if strings.Contains(f.Raw, "before restart") {
				t.Error("acked line replayed")
			}
		}
		return n == 1
	})

	// refresh emits NAMES + TOPIC; replies flow as lines
	link2.Refresh("oz", "ircd.chat")
	waitFor(t, "NAMES+TOPIC on wire", func() bool {
		return ircd.count("NAMES ") >= 1 && ircd.count("TOPIC ") >= 1
	})
	waitFor(t, "353/332 replies to brain2", func() bool {
		mu.Lock()
		defer mu.Unlock()
		var names, topic bool
		for _, f := range got2 {
			if strings.Contains(f.Raw, " 353 ") && strings.Contains(f.Raw, "bob") {
				names = true
			}
			if strings.Contains(f.Raw, " 332 ") {
				topic = true
			}
		}
		return names && topic
	})

	// send from reattached brain lands; still one connection
	if err := link2.Send("oz", "ircd.chat", "req-1", "PRIVMSG #casuconsulto :back"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "privmsg on wire", func() bool {
		return ircd.count("PRIVMSG #casuconsulto :back") == 1
	})
	if n := ircd.connCount(); n != 1 {
		t.Fatalf("irc connections after brain restart = %d, want 1", n)
	}
	if n := ircd.count("JOIN "); n != 1 {
		t.Fatalf("JOIN sent %d times, want 1 (no rejoin flap)", n)
	}
	// raw QUIT refused
	if err := link2.Send("oz", "ircd.chat", "req-2", "QUIT :nope"); err == nil {
		t.Fatal("raw QUIT accepted via holder send")
	}
}

func TestRingOverflowGap(t *testing.T) {
	ircd := newFakeIRC(t)
	port := ircd.ln.Addr().(*net.TCPAddr).Port
	plain := false
	cfg := config.Config{
		IRCSendDelayMS: 1,
		HolderBuffer:   5,
		Users: []config.UserConfig{{
			Name: "oz",
			Servers: []config.ServerConfig{{
				Name: "ircd.chat", Host: "127.0.0.1", Port: port, TLS: &plain,
				Nick: "oz", User: "oz", Realname: "oz",
				Channels: []string{"#c"},
			}},
		}},
	}
	h := New(cfg, "test", t.Logf)
	sock := filepath.Join(t.TempDir(), "holder.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.Serve(ctx, sock) }()
	select {
	case <-ircd.joined:
	case <-time.After(5 * time.Second):
		t.Fatal("never joined")
	}
	for i := 0; i < 20; i++ {
		ircd.send(fmt.Sprintf(":alice!a@host PRIVMSG #c :msg %d", i))
	}
	time.Sleep(200 * time.Millisecond)
	var mu sync.Mutex
	var gaps []Frame
	link, err := Dial(ctx, sock, "brain", map[string]uint64{"oz@ircd.chat": 0},
		func(f Frame) {
			if f.Type == "gap" {
				mu.Lock()
				gaps = append(gaps, f)
				mu.Unlock()
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	waitFor(t, "gap frame", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(gaps) == 1 && gaps[0].Dropped > 0
	})
}

func TestSecondHelloFencesFirst(t *testing.T) {
	cfg := config.Config{HolderBuffer: 10}
	h := New(cfg, "test", t.Logf)
	sock := filepath.Join(t.TempDir(), "holder.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.Serve(ctx, sock) }()
	waitFor(t, "socket", func() bool {
		_, err := net.Dial("unix", sock)
		return err == nil
	})
	link1, err := Dial(ctx, sock, "brain1", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	link2, err := Dial(ctx, sock, "brain2", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer link2.Close()
	select {
	case <-link1.Closed():
	case <-time.After(3 * time.Second):
		t.Fatal("first brain not fenced")
	}
}
