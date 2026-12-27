package daemon

import "testing"

// dec 27 2026: joins rendered in hardchats, part/quit lines
// missing. verified live: quit rows sat in the archive with
// channel="" (ping timeout / connection closed), dropped by kv
// normalize, skipped by ws/recent. quit/nick must fan out one
// row per channel the nick was in; part already carries its
// channel and must pass through untouched.
func TestQuitNickFanoutPerChannel(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	d.HandleEvent(ev("j1", 100, "join", "#tcpdirect", "hughmungus", ""))
	d.HandleEvent(ev("j2", 101, "join", "#other", "hughmungus", ""))
	d.HandleEvent(ev("j3", 102, "join", "#tcpdirect", "dwaan", ""))
	d.HandleEvent(ev("q1", 103, "quit", "", "hughmungus", "Ping timeout: 4 minutes"))
	// nick change fans out too, target = new nick
	nick := ev("n1", 104, "nick", "", "dwaan", "dwaan2")
	nick.Target = "dwaan2"
	d.HandleEvent(nick)
	// part carries its channel: single row, unchanged
	d.HandleEvent(ev("p1", 105, "part", "#tcpdirect", "dwaan2", "bye"))
	// quit from a nick in no channel: kept once, channel-less
	d.HandleEvent(ev("q2", 106, "quit", "", "ghost", "gone"))

	got := map[string][]string{} // type -> channels
	ids := map[string]bool{}
	for _, e := range d.bufferEvents() {
		got[e.Type] = append(got[e.Type], e.Channel)
		if ids[e.ID] {
			t.Fatalf("duplicate event id %q", e.ID)
		}
		ids[e.ID] = true
	}
	if len(got["quit"]) != 3 {
		t.Fatalf("quit rows = %v, want 2 fanned + 1 channel-less", got["quit"])
	}
	quitChans := map[string]bool{}
	for _, ch := range got["quit"] {
		quitChans[ch] = true
	}
	if !quitChans["#tcpdirect"] || !quitChans["#other"] || !quitChans[""] {
		t.Fatalf("quit channels = %v", got["quit"])
	}
	if len(got["nick"]) != 1 || got["nick"][0] != "#tcpdirect" {
		t.Fatalf("nick rows = %v, want [#tcpdirect]", got["nick"])
	}
	if len(got["part"]) != 1 || got["part"][0] != "#tcpdirect" {
		t.Fatalf("part rows = %v, want [#tcpdirect]", got["part"])
	}
}
