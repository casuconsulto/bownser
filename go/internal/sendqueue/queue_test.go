// f7 send queue, translated from tests/test_send_queue.py.
package sendqueue

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSanitizeAndSplit(t *testing.T) {
	lines := SanitizeAndSplit("Hello\r\nWorld\rAgain\nTest\x00Injection\r\n")
	want := []string{"Hello", "World", "Again", "TestInjection"}
	if len(lines) != len(want) {
		t.Fatalf("lines = %q", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("lines = %q, want %q", lines, want)
		}
	}
	if got := SanitizeAndSplit(""); got != nil {
		t.Fatalf("empty = %q", got)
	}
	if got := SanitizeAndSplit("\r\n\x00\n  \n"); got != nil {
		t.Fatalf("blank-only = %q", got)
	}
	// injection attempt: embedded crlf becomes separate lines,
	// never one line carrying a second command
	lines = SanitizeAndSplit("hi\r\nQUIT :bye")
	if len(lines) != 2 || lines[0] != "hi" || lines[1] != "QUIT :bye" {
		t.Fatalf("injection split = %q", lines)
	}
}

func TestFormatIRCCommand(t *testing.T) {
	cases := []struct {
		kind, channel, text string
		want                []string
	}{
		{"privmsg", "#general", "Line 1\nLine 2",
			[]string{"PRIVMSG #general :Line 1", "PRIVMSG #general :Line 2"}},
		{"message", "#general", "hi", // ui kind; daemon passes through, queue defaults
			[]string{"PRIVMSG #general :hi"}},
		{"action", "#general", "waves\nsmiles",
			[]string{"PRIVMSG #general :\x01ACTION waves\x01",
				"PRIVMSG #general :\x01ACTION smiles\x01"}},
		{"join", "#chan1,#chan2", "", []string{"JOIN #chan1", "JOIN #chan2"}},
		{"join", "", "#chan3", []string{"JOIN #chan3"}},
		{"part", "#chan1", "Leaving now", []string{"PART #chan1 :Leaving now"}},
		{"part", "#chan1", "", []string{"PART #chan1"}},
		{"raw", "", "PONG 12345\r\nMODE #chan +o user",
			[]string{"PONG 12345", "MODE #chan +o user"}},
		{"PRIVMSG", "#general", "case", []string{"PRIVMSG #general :case"}},
		{"", "#general", "default kind", []string{"PRIVMSG #general :default kind"}},
	}
	for _, tc := range cases {
		got := FormatIRCCommand(tc.kind, tc.channel, tc.text)
		if len(got) != len(tc.want) {
			t.Fatalf("%s: got %q want %q", tc.kind, got, tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("%s: got %q want %q", tc.kind, got, tc.want)
			}
		}
	}
}

type recorder struct {
	mu     sync.Mutex
	lines  []string
	times  []time.Time
	acked  []string
	echoed [][2]string
}

func (r *recorder) send(line string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	r.times = append(r.times, time.Now())
	return nil
}

func (r *recorder) ack(ids []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.acked = append(r.acked, ids...)
}

func (r *recorder) echo(msg Message, line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.echoed = append(r.echoed, [2]string{msg.ID, line})
}

func (r *recorder) snapshot() ([]string, []time.Time, []string, [][2]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...),
		append([]time.Time(nil), r.times...),
		append([]string(nil), r.acked...),
		append([][2]string(nil), r.echoed...)
}

func TestFloodPacingAndAck(t *testing.T) {
	rec := &recorder{}
	q := New(Options{
		Send: rec.send, Delay: 100 * time.Millisecond,
		OnAck: rec.ack, OnEcho: rec.echo,
		Logf: func(string, ...any) {},
	})
	q.Start()
	defer q.Stop()
	q.Enqueue(Message{ID: "msg-1", Channel: "#general", Text: "Hello world", Kind: "privmsg"})
	q.Enqueue(Message{ID: "msg-2", Channel: "#general", Text: "Multi\nLine", Kind: "privmsg"})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		lines, _, acked, _ := rec.snapshot()
		if len(lines) == 3 && len(acked) == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	lines, times, acked, echoed := rec.snapshot()
	want := []string{
		"PRIVMSG #general :Hello world",
		"PRIVMSG #general :Multi",
		"PRIVMSG #general :Line",
	}
	if len(lines) != 3 {
		t.Fatalf("lines = %q", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("lines = %q", lines)
		}
	}
	if d := times[1].Sub(times[0]); d < 80*time.Millisecond {
		t.Fatalf("pacing delta1 = %v", d)
	}
	if d := times[2].Sub(times[1]); d < 80*time.Millisecond {
		t.Fatalf("pacing delta2 = %v", d)
	}
	if len(acked) != 2 || acked[0] != "msg-1" || acked[1] != "msg-2" {
		t.Fatalf("acked = %v", acked)
	}
	if len(echoed) != 3 || echoed[0][0] != "msg-1" || echoed[1][0] != "msg-2" || echoed[2][0] != "msg-2" {
		t.Fatalf("echoed = %v", echoed)
	}
}

func TestEmptyMessageAckedWithoutSend(t *testing.T) {
	rec := &recorder{}
	q := New(Options{
		Send: rec.send, Delay: time.Millisecond, OnAck: rec.ack,
		Logf: func(string, ...any) {},
	})
	q.Start()
	defer q.Stop()
	q.Enqueue(Message{ID: "empty-1", Channel: "#c", Text: "\r\n\x00", Kind: "privmsg"})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, _, acked, _ := rec.snapshot()
		if len(acked) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	lines, _, acked, _ := rec.snapshot()
	if len(lines) != 0 || len(acked) != 1 || acked[0] != "empty-1" {
		t.Fatalf("lines=%q acked=%v", lines, acked)
	}
}

func TestSendFailureNoAckAndQueueContinues(t *testing.T) {
	rec := &recorder{}
	fail := true
	var mu sync.Mutex
	q := New(Options{
		Send: func(line string) error {
			mu.Lock()
			defer mu.Unlock()
			if fail {
				fail = false
				return errors.New("socket down")
			}
			return rec.send(line)
		},
		Delay: time.Millisecond, OnAck: rec.ack, OnEcho: rec.echo,
		Logf: func(string, ...any) {},
	})
	q.Start()
	defer q.Stop()
	q.Enqueue(Message{ID: "bad", Channel: "#c", Text: "one\ntwo", Kind: "privmsg"})
	q.Enqueue(Message{ID: "good", Channel: "#c", Text: "three", Kind: "privmsg"})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, _, acked, _ := rec.snapshot()
		if len(acked) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	lines, _, acked, echoed := rec.snapshot()
	// first line failed -> rest of that message skipped, no ack;
	// next message still sent and acked
	if len(lines) != 1 || lines[0] != "PRIVMSG #c :three" {
		t.Fatalf("lines = %q", lines)
	}
	if len(acked) != 1 || acked[0] != "good" {
		t.Fatalf("acked = %v", acked)
	}
	if len(echoed) != 1 {
		t.Fatalf("echoed = %v", echoed)
	}
}

func TestStopDoesNotDrain(t *testing.T) {
	// python stop() cancels the worker: pending sends stay unacked
	// in the outbox and redeliver next start. f10 relies on this.
	rec := &recorder{}
	q := New(Options{
		Send: rec.send, Delay: 200 * time.Millisecond, OnAck: rec.ack,
		Logf: func(string, ...any) {},
	})
	q.Start()
	q.Enqueue(Message{ID: "a", Channel: "#c", Text: "first", Kind: "privmsg"})
	q.Enqueue(Message{ID: "b", Channel: "#c", Text: "second", Kind: "privmsg"})
	time.Sleep(50 * time.Millisecond) // first sent, second pacing
	q.Stop()
	lines, _, acked, _ := rec.snapshot()
	if len(lines) != 1 || len(acked) != 1 || acked[0] != "a" {
		t.Fatalf("lines=%q acked=%v", lines, acked)
	}
	if q.PendingCount() != 0 {
		// second was dequeued and interrupted, or still queued:
		// either way it was not sent/acked. python: task cancelled
		// mid-sleep, item already dequeued.
		t.Logf("pending after stop = %d", q.PendingCount())
	}
}
