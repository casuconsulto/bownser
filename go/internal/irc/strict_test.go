package irc

// f28 strict identity: child users (tacitus) never fall back to an
// alt nick on 433 and never continue unidentified on sasl failure.
// the connection drops, a fatal reason sticks for the supervisor,
// and nobody gets ghosted.

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestClientStrictNickCollision433Disconnects(t *testing.T) {
	fs := newFakeServer(t, func(line string) []string {
		if strings.HasPrefix(line, "NICK ") {
			return []string{":irc.mock 433 * tacitus :Nickname is already in use"}
		}
		return nil
	})
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: fs.port(), TLS: false,
		Nick: "tacitus", User: "tacitus", Realname: "tacitus",
		Channels: []string{"#hardchats-test"}, StrictNick: true,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { client.ReadLoop(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("read loop kept running after strict 433")
	}
	for _, line := range fs.got() {
		if strings.HasPrefix(line, "NICK tacitus_") {
			t.Fatalf("alt nick attempted: %v", fs.got())
		}
		if strings.HasPrefix(line, "JOIN ") {
			t.Fatalf("joined despite nick collision: %v", fs.got())
		}
	}
	if client.Fatal() == "" || !strings.Contains(client.Fatal(), "433") {
		t.Fatalf("fatal = %q, want 433 reason", client.Fatal())
	}
	if client.IsConnected() {
		t.Fatal("still connected after strict 433")
	}
	client.ClearFatal()
	if client.Fatal() != "" {
		t.Fatal("ClearFatal did not clear")
	}
}

func TestClientStrictSASLFailureDisconnects(t *testing.T) {
	fs := newFakeServer(t, func(line string) []string {
		switch {
		case strings.HasPrefix(line, "CAP REQ"):
			return []string{":irc.mock CAP * ACK :sasl"}
		case line == "AUTHENTICATE PLAIN":
			return []string{"AUTHENTICATE :+"}
		case strings.HasPrefix(line, "AUTHENTICATE "):
			return []string{":irc.mock 904 tacitus :SASL authentication failed"}
		}
		return nil
	})
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: fs.port(), TLS: false,
		Nick: "tacitus", User: "tacitus", Realname: "tacitus",
		Channels: []string{"#hardchats-test"}, StrictNick: true,
		SASLUser: "tacitus", SASLPass: "wrong",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { client.ReadLoop(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("read loop kept running after strict sasl failure")
	}
	for _, line := range fs.got() {
		if strings.HasPrefix(line, "JOIN ") {
			t.Fatalf("joined unidentified: %v", fs.got())
		}
	}
	if !strings.Contains(client.Fatal(), "904") {
		t.Fatalf("fatal = %q, want 904 reason", client.Fatal())
	}
}
