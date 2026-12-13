// f10: ctx cancel must still deliver the polite QUIT on the wire
// (python disconnect() sends QUIT before closing; a read-loop that
// closes the socket on cancel would eat it).
package irc

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestReadLoopCancelSendsQuit(t *testing.T) {
	fs := newFakeServer(t, func(line string) []string {
		if line == "CAP END" {
			return []string{":irc.mock 001 test_bot :Welcome"}
		}
		return nil
	})
	client := NewClient(ClientConfig{
		Server: "127.0.0.1", Port: fs.port(), TLS: false,
		Nick: "test_bot", User: "test_bot", Realname: "test",
		Channels: []string{"#chan"},
		Logf:     func(string, ...any) {},
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		client.ReadLoop(ctx)
		close(done)
	}()
	fs.waitFor(t, "JOIN #chan")
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("read loop did not exit on cancel")
	}
	fs.waitFor(t, "QUIT :Bouncer disconnecting")
	if client.IsConnected() {
		t.Fatal("client still connected after cancel")
	}
	// disconnect is idempotent, no second QUIT
	client.Disconnect()
	quits := 0
	for _, line := range fs.got() {
		if strings.HasPrefix(line, "QUIT") {
			quits++
		}
	}
	if quits != 1 {
		t.Fatalf("QUIT sent %d times", quits)
	}
}
