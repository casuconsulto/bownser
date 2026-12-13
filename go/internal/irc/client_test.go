// f2 irc connection: translated from go/tests/spec/bouncer-port.ptest
// and tests/test_irc_client.py (local fake server, never real irc).
package irc

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer mirrors MockIrcServer in tests/test_irc_client.py,
// with scriptable replies.
type fakeServer struct {
	ln     net.Listener
	mu     sync.Mutex
	lines  []string
	conns  []net.Conn
	reply  func(line string) []string
	notify chan string
}

func newFakeServer(t *testing.T, reply func(string) []string) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeServer{ln: ln, reply: reply, notify: make(chan string, 256)}
	go fs.accept()
	t.Cleanup(fs.close)
	return fs
}

func (fs *fakeServer) accept() {
	for {
		conn, err := fs.ln.Accept()
		if err != nil {
			return
		}
		fs.mu.Lock()
		fs.conns = append(fs.conns, conn)
		fs.mu.Unlock()
		go fs.handle(conn)
	}
}

func (fs *fakeServer) handle(conn net.Conn) {
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		fs.mu.Lock()
		fs.lines = append(fs.lines, line)
		fs.mu.Unlock()
		fs.notify <- line
		if fs.reply != nil {
			for _, r := range fs.reply(line) {
				fmt.Fprintf(conn, "%s\r\n", r)
			}
		}
	}
}

func (fs *fakeServer) port() int { return fs.ln.Addr().(*net.TCPAddr).Port }

func (fs *fakeServer) got() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]string(nil), fs.lines...)
}

func (fs *fakeServer) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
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

func (fs *fakeServer) send(line string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, c := range fs.conns {
		fmt.Fprintf(c, "%s\r\n", line)
	}
}

func (fs *fakeServer) close() {
	fs.ln.Close()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, c := range fs.conns {
		c.Close()
	}
}

// python mock script: sasl ack -> challenge -> 903; cap end -> 001.
func saslScript(line string) []string {
	switch {
	case strings.HasPrefix(line, "CAP REQ :sasl"):
		return []string{":irc.mock CAP * ACK :sasl"}
	case line == "AUTHENTICATE PLAIN":
		return []string{"AUTHENTICATE :+"}
	case strings.HasPrefix(line, "AUTHENTICATE "):
		return []string{":irc.mock 903 user :SASL authentication successful"}
	case line == "CAP END":
		return []string{":irc.mock 001 test_bot :Welcome to the Mock IRC Network"}
	}
	return nil
}

func TestClientSASLAndJoin(t *testing.T) {
	fs := newFakeServer(t, saslScript)
	var mu sync.Mutex
	var events []*Event
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: fs.port(), TLS: false,
		Nick: "test_bot", User: "test_bot", Realname: "Test Bot",
		Channels: []string{"#channel1", "#channel2"},
		SASLUser: "test_sasl_user", SASLPass: "secret",
		OnEvent: func(ev *Event) error {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			return nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	go client.ReadLoop(ctx)
	defer client.Disconnect()

	fs.waitFor(t, "JOIN #channel2")
	lines := fs.got()
	contains := func(want string) bool {
		for _, l := range lines {
			if l == want {
				return true
			}
		}
		return false
	}
	expectedB64 := base64.StdEncoding.EncodeToString(
		[]byte("test_sasl_user\x00test_sasl_user\x00secret"))
	for _, want := range []string{
		"CAP LS 302",
		"CAP REQ :sasl",
		"AUTHENTICATE PLAIN",
		"AUTHENTICATE " + expectedB64,
		"CAP END",
		"NICK test_bot",
		"USER test_bot 0 * :Test Bot",
		// nickserv identify fallback fires on 001 when a sasl
		// password is set (python behavior, even after sasl ok).
		"PRIVMSG NickServ :IDENTIFY secret",
		"JOIN #channel1",
		"JOIN #channel2",
	} {
		if !contains(want) {
			t.Errorf("server never received %q; got %v", want, lines)
		}
	}
	if !client.IsRegistered() || !client.IsConnected() {
		t.Errorf("registered=%v connected=%v", client.IsRegistered(), client.IsConnected())
	}

	// ping answered with pong, token verbatim.
	fs.send("PING :irc.mock")
	fs.waitFor(t, "PONG :irc.mock")

	// inbound privmsg dispatched as structured event.
	fs.send(":alice!a@h PRIVMSG #channel1 :hello go")
	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("no event dispatched")
		case <-time.After(10 * time.Millisecond):
		}
	}
	mu.Lock()
	ev := events[len(events)-1]
	mu.Unlock()
	if ev.Type != "privmsg" || ev.Nick != "alice" || ev.Text != "hello go" {
		t.Errorf("event = %+v", ev)
	}
}

func TestClientNoSASLCapEndImmediately(t *testing.T) {
	fs := newFakeServer(t, func(line string) []string {
		if line == "CAP END" {
			return []string{":irc.mock 001 plain_bot :Welcome"}
		}
		return nil
	})
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: fs.port(),
		Nick: "plain_bot", User: "plain[bot]", Realname: "Plain",
		Channels: []string{" #chan "},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	go client.ReadLoop(ctx)
	defer client.Disconnect()

	fs.waitFor(t, "JOIN #chan") // channel names trimmed on join
	lines := fs.got()
	for _, l := range lines {
		if strings.HasPrefix(l, "CAP REQ") || strings.HasPrefix(l, "AUTHENTICATE") ||
			strings.Contains(l, "NickServ") {
			t.Errorf("unexpected line without sasl creds: %q (all: %v)", l, lines)
		}
	}
	// brackets in USER ident are scrubbed to underscores (python).
	found := false
	for _, l := range lines {
		if l == "USER plain_bot_ 0 * :Plain" {
			found = true
		}
	}
	if !found {
		t.Errorf("cleaned USER line missing; got %v", lines)
	}
}

func TestClientSASLFailureContinuesRegistration(t *testing.T) {
	fs := newFakeServer(t, func(line string) []string {
		switch {
		case strings.HasPrefix(line, "CAP REQ"):
			return []string{":irc.mock CAP * ACK :sasl"}
		case line == "AUTHENTICATE PLAIN":
			return []string{"AUTHENTICATE +"}
		case strings.HasPrefix(line, "AUTHENTICATE "):
			return []string{":irc.mock 904 user :SASL authentication failed"}
		case line == "CAP END":
			return []string{":irc.mock 001 test_bot :Welcome"}
		}
		return nil
	})
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: fs.port(),
		Nick: "test_bot", User: "test_bot", Realname: "Test",
		Channels: []string{"#c"}, SASLUser: "u", SASLPass: "wrong",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	go client.ReadLoop(ctx)
	defer client.Disconnect()
	// 904 -> CAP END -> 001 -> join: registration continues.
	fs.waitFor(t, "JOIN #c")
}

func TestClientNickCollision433(t *testing.T) {
	fs := newFakeServer(t, func(line string) []string {
		if line == "CAP END" {
			return []string{":irc.mock 433 * taken :Nickname is already in use"}
		}
		return nil
	})
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: fs.port(),
		Nick: "taken", User: "taken", Realname: "T",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	go client.ReadLoop(ctx)
	defer client.Disconnect()

	deadline := time.After(3 * time.Second)
	for {
		for _, l := range fs.got() {
			if strings.HasPrefix(l, "NICK taken_") {
				if client.Nick() != strings.TrimPrefix(l, "NICK ") {
					t.Errorf("client nick %q != sent %q", client.Nick(), l)
				}
				return
			}
		}
		select {
		case <-fs.notify:
		case <-deadline:
			t.Fatalf("no alt nick tried; got %v", fs.got())
		}
	}
}

func TestClientTLSConnects(t *testing.T) {
	// self-signed local tls server: python uses CERT_NONE +
	// check_hostname=False with SNI, so go must connect too.
	cert := selfSigned(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	lines := make(chan string, 16)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			lines <- strings.TrimRight(sc.Text(), "\r\n")
		}
	}()
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, TLS: true,
		Nick: "tls_bot", User: "tls_bot", Realname: "TLS",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("tls connect: %v", err)
	}
	defer client.Disconnect()
	select {
	case l := <-lines:
		if l != "CAP LS 302" {
			t.Errorf("first tls line = %q", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no line over tls")
	}
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestSendRawSanitizesAndMasksLogs(t *testing.T) {
	fs := newFakeServer(t, nil)
	var logs []string
	var mu sync.Mutex
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: fs.port(),
		Nick: "b", User: "b", Realname: "B",
		Logf: func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect()

	// embedded crlf stripped, never protocol injection.
	if err := client.SendRaw("PRIVMSG #c :hi\r\nQUIT :injected"); err != nil {
		t.Fatal(err)
	}
	fs.waitFor(t, "PRIVMSG #c :hiQUIT :injected")

	if err := client.SendRaw("AUTHENTICATE dXNlcg=="); err != nil {
		t.Fatal(err)
	}
	if err := client.SendRaw("PRIVMSG NickServ :IDENTIFY hunter2"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if strings.Contains(joined, "dXNlcg==") || strings.Contains(joined, "hunter2") {
		t.Errorf("secret leaked into logs:\n%s", joined)
	}
	if !strings.Contains(joined, "AUTHENTICATE [MASKED]") ||
		!strings.Contains(joined, "IDENTIFY [MASKED]") {
		t.Errorf("masking log lines missing:\n%s", joined)
	}

	client.Disconnect()
	if client.IsConnected() {
		t.Error("still connected after disconnect")
	}
	if err := client.SendRaw("PING x"); err == nil {
		t.Error("SendRaw after disconnect should error")
	}
	// polite quit on disconnect (python disconnect()).
	fs.waitFor(t, "QUIT :Bouncer disconnecting")
}
