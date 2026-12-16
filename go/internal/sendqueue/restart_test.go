package sendqueue

// f29 kill switch: a child session's queue stops on disable and
// starts again on re-enable, so Start/Stop must cycle cleanly.

import (
	"sync"
	"testing"
	"time"
)

func TestQueueRestartCycles(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	q := New(Options{
		Send: func(line string) error {
			mu.Lock()
			sent = append(sent, line)
			mu.Unlock()
			return nil
		},
		Delay: time.Millisecond,
		Logf:  func(string, ...any) {},
	})
	for cycle, text := range []string{"one", "two", "three"} {
		q.Start()
		q.Enqueue(Message{Channel: "#x", Text: text, Kind: "privmsg"})
		deadline := time.Now().Add(2 * time.Second)
		for {
			mu.Lock()
			n := len(sent)
			mu.Unlock()
			if n == cycle+1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("cycle %d: sent=%v", cycle, sent)
			}
			time.Sleep(5 * time.Millisecond)
		}
		q.Stop()
	}
}
