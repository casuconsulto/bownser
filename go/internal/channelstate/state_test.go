// f4 channel state: translated from go/tests/spec/bouncer-port.ptest,
// tests/test_channel_state.py and tests/test_dm_conversation.py.
package channelstate

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/casuconsulto/bownser/go/internal/irc"
)

func ev(typ, channel, nick, target, text string, extra map[string]any) *irc.Event {
	if channel == "" && typ != "quit" && typ != "nick" {
		channel = "#tcpdirect"
	}
	return &irc.Event{Type: typ, Channel: channel, Nick: nick, Target: target, Text: text, Extra: extra}
}

func TestParseNamesEntry(t *testing.T) {
	nick, modes := ParseNamesEntry("alice")
	if nick != "alice" || len(modes) != 0 {
		t.Errorf("plain = %q %v", nick, modes)
	}
	nick, modes = ParseNamesEntry("@+alice")
	if nick != "alice" || !reflect.DeepEqual(modes, map[byte]bool{'o': true, 'v': true}) {
		t.Errorf("stacked = %q %v", nick, modes)
	}
	nick, modes = ParseNamesEntry("~carol")
	if nick != "carol" || !reflect.DeepEqual(modes, map[byte]bool{'q': true}) {
		t.Errorf("owner = %q %v", nick, modes)
	}
}

func TestParseModeLine(t *testing.T) {
	got := ParseModeLine("+oo-v alice bob carol")
	want := []ModeChange{
		{Adding: true, Letter: 'o', Target: "alice"},
		{Adding: true, Letter: 'o', Target: "bob"},
		{Adding: false, Letter: 'v', Target: "carol"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("multi = %+v want %+v", got, want)
	}
	// +m takes no parameter; the nick after it belongs to +o.
	got = ParseModeLine("+mo alice")
	want = []ModeChange{
		{Adding: true, Letter: 'm'},
		{Adding: true, Letter: 'o', Target: "alice"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("channel mode = %+v want %+v", got, want)
	}
	// ban consumes its mask.
	got = ParseModeLine("+b *!*@bad.host")
	want = []ModeChange{{Adding: true, Letter: 'b', Target: "*!*@bad.host"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ban = %+v want %+v", got, want)
	}
}

func TestNamesStagingCommitsOnlyOn366(t *testing.T) {
	st := New("")
	st.ApplyEvent(ev("names", "", "", "", "", map[string]any{"names": []string{"@alice", "+bob", "carol"}}))
	if got := st.Snapshot("#tcpdirect"); len(got) != 0 {
		t.Errorf("staged snapshot = %v, want empty", got)
	}
	st.ApplyEvent(ev("names", "", "", "", "", map[string]any{"names": []string{"dave"}}))
	if got := st.Snapshot("#tcpdirect"); len(got) != 0 {
		t.Errorf("still staged = %v", got)
	}
	if !st.ApplyEvent(ev("names_end", "", "", "", "", nil)) {
		t.Error("names_end should report change")
	}
	want := []User{
		{Nick: "alice", Modes: "o", Prefix: "@"},
		{Nick: "bob", Modes: "v", Prefix: "+"},
		{Nick: "carol", Modes: "", Prefix: ""},
		{Nick: "dave", Modes: "", Prefix: ""},
	}
	if got := st.Snapshot("#tcpdirect"); !reflect.DeepEqual(got, want) {
		t.Errorf("snapshot = %+v want %+v", got, want)
	}
}

func TestNamesReplaceStaleMembers(t *testing.T) {
	st := New("")
	st.ApplyEvent(ev("join", "", "alice", "", "", nil))
	st.ApplyEvent(ev("join", "", "mallory", "", "", nil))
	st.ApplyEvent(ev("names", "", "", "", "", map[string]any{"names": []string{"alice"}}))
	st.ApplyEvent(ev("names_end", "", "", "", "", nil))
	snap := st.Snapshot("#tcpdirect")
	if len(snap) != 1 || snap[0].Nick != "alice" {
		t.Errorf("snapshot = %+v", snap)
	}
}

func TestJoinPartQuitNick(t *testing.T) {
	st := New("")
	st.ApplyEvent(ev("join", "", "Alice", "", "", nil))
	st.ApplyEvent(ev("join", "", "bob", "", "", nil))
	if got := nicks(st.Snapshot("#tcpdirect")); !reflect.DeepEqual(got, []string{"Alice", "bob"}) {
		t.Errorf("nicks = %v", got)
	}
	// nicks are case-insensitive: a part from "ALICE" removes Alice.
	if !st.ApplyEvent(ev("part", "", "ALICE", "", "", nil)) {
		t.Error("part should report change")
	}
	if got := nicks(st.Snapshot("#tcpdirect")); !reflect.DeepEqual(got, []string{"bob"}) {
		t.Errorf("after part = %v", got)
	}
	st.ApplyEvent(ev("join", "#other", "carol", "", "", nil))
	if !st.ApplyEvent(ev("quit", "", "bob", "", "", nil)) {
		t.Error("quit should report change")
	}
	if got := st.Snapshot("#tcpdirect"); len(got) != 0 {
		t.Errorf("after quit = %v", got)
	}
	if got := nicks(st.Snapshot("#other")); !reflect.DeepEqual(got, []string{"carol"}) {
		t.Errorf("other channel touched by quit: %v", got)
	}
	st.ApplyEvent(ev("join", "", "dave", "", "", nil))
	if !st.ApplyEvent(ev("nick", "", "dave", "david", "david", nil)) {
		t.Error("nick should report change")
	}
	if got := nicks(st.Snapshot("#tcpdirect")); !reflect.DeepEqual(got, []string{"david"}) {
		t.Errorf("after nick = %v", got)
	}
}

func nicks(users []User) []string {
	out := []string{}
	for _, u := range users {
		out = append(out, u.Nick)
	}
	return out
}

func TestModeChanges(t *testing.T) {
	st := New("")
	for _, n := range []string{"alice", "bob", "carol"} {
		st.ApplyEvent(ev("join", "", n, "", "", nil))
	}
	if !st.ApplyEvent(ev("mode", "", "op", "", "+oo-v alice bob carol", nil)) {
		t.Error("mode should report change")
	}
	snap := map[string]User{}
	for _, u := range st.Snapshot("#tcpdirect") {
		snap[u.Nick] = u
	}
	if snap["alice"].Modes != "o" || snap["alice"].Prefix != "@" ||
		snap["bob"].Modes != "o" || snap["carol"].Modes != "" {
		t.Errorf("snap = %+v", snap)
	}
	if got := nicks(st.Snapshot("#tcpdirect")); !reflect.DeepEqual(got, []string{"alice", "bob", "carol"}) {
		t.Errorf("order = %v (ops first, then alpha)", got)
	}
	if !st.ApplyEvent(ev("mode", "", "op", "", "-o alice", nil)) {
		t.Error("deop should report change")
	}
	if got := st.Snapshot("#tcpdirect")[0].Nick; got != "bob" {
		t.Errorf("first after deop = %q", got)
	}
	// de-voicing someone with no voice is not a change.
	if st.ApplyEvent(ev("mode", "", "op", "", "-v carol", nil)) {
		t.Error("no-op mode reported change")
	}
}

func TestModeForUnknownNickRecordsThem(t *testing.T) {
	st := New("")
	if !st.ApplyEvent(ev("mode", "", "op", "", "+v ghost", nil)) {
		t.Error("mode for ghost should report change")
	}
	want := []User{{Nick: "ghost", Modes: "v", Prefix: "+"}}
	if got := st.Snapshot("#tcpdirect"); !reflect.DeepEqual(got, want) {
		t.Errorf("snapshot = %+v", got)
	}
}

func TestKickAndKickSelf(t *testing.T) {
	st := New("")
	st.ApplyEvent(ev("join", "", "alice", "", "", nil))
	st.ApplyEvent(ev("join", "", "bob", "", "", nil))
	if !st.ApplyEvent(ev("kick", "", "alice", "bob", "", map[string]any{"victim": "bob"})) {
		t.Error("kick should report change")
	}
	if got := nicks(st.Snapshot("#tcpdirect")); !reflect.DeepEqual(got, []string{"alice"}) {
		t.Errorf("after kick = %v", got)
	}

	st2 := New("oz[bouncer]")
	st2.ApplyEvent(ev("join", "", "alice", "", "", nil))
	st2.ApplyEvent(ev("join", "", "oz[bouncer]", "", "", nil))
	if !st2.ApplyEvent(ev("kick", "", "alice", "oz[bouncer]", "", map[string]any{"victim": "oz[bouncer]"})) {
		t.Error("kick-self should report change")
	}
	// cleared, not merely emptied: snapshot_all reports [] so the
	// api overwrites the old stored list.
	all := st2.SnapshotAll()
	if users, ok := all["#tcpdirect"]; !ok || len(users) != 0 {
		t.Errorf("snapshot_all = %v, want {#tcpdirect: []}", all)
	}
}

func TestPrefixFor(t *testing.T) {
	st := New("")
	if got := st.PrefixFor("#c", "alice"); got != "" {
		t.Errorf("unknown = %q", got)
	}
	st.Add("#c", "alice", map[byte]bool{'o': true})
	if got := st.PrefixFor("#c", "alice"); got != "@" {
		t.Errorf("alice = %q", got)
	}
	if got := st.PrefixFor("#c", "ALICE"); got != "@" {
		t.Errorf("ALICE = %q (case-insensitive)", got)
	}
	st.Add("#c", "bob", map[byte]bool{'v': true})
	if got := st.PrefixFor("#c", "bob"); got != "+" {
		t.Errorf("bob = %q", got)
	}
	st.Add("#c", "carol", map[byte]bool{'o': true, 'v': true})
	if got := st.PrefixFor("#c", "carol"); got != "@" {
		t.Errorf("carol = %q (highest mode wins)", got)
	}
	if got := st.PrefixFor("#other", "alice"); got != "" {
		t.Errorf("other channel = %q", got)
	}
	if got := st.PrefixFor("#c", "nobody"); got != "" {
		t.Errorf("nobody = %q", got)
	}
}

func TestClearAllTombstones(t *testing.T) {
	st := New("")
	st.ApplyEvent(ev("join", "", "alice", "", "", nil))
	if !st.ClearAll() {
		t.Error("clear_all should report change")
	}
	all := st.SnapshotAll()
	if users, ok := all["#tcpdirect"]; !ok || len(users) != 0 {
		t.Errorf("snapshot_all = %v", all)
	}
	if st.ClearAll() {
		t.Error("second clear_all with nothing live is not a change")
	}
	st.ApplyEvent(ev("join", "", "bob", "", "", nil))
	want := []User{{Nick: "bob", Modes: "", Prefix: ""}}
	if got := st.Snapshot("#tcpdirect"); !reflect.DeepEqual(got, want) {
		t.Errorf("after rejoin = %+v", got)
	}
}

// users snapshot payload shape: {"#chan": [{"nick","modes","prefix"}]}
func TestSnapshotJSONShape(t *testing.T) {
	st := New("")
	st.Add("#c", "alice", map[byte]bool{'o': true, 'v': true})
	b, err := json.Marshal(st.SnapshotAll())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"#c":[{"nick":"alice","modes":"ov","prefix":"@"}]}`
	if string(b) != want {
		t.Errorf("json = %s want %s", b, want)
	}
}

// dm conversations (test_dm_conversation.py): privmsg/action with
// no channel get tagged with the sender; notice dms do not. role
// prefix stamped on chat lines at receipt.
func TestProcessEventDMAndPrefix(t *testing.T) {
	st := New("test_bouncer")
	st.Add("#test_chan", "alice", map[byte]bool{'o': true})

	dm := &irc.Event{Type: "privmsg", Channel: "", Nick: "alice", Target: "test_bouncer", Text: "hello"}
	st.ProcessEvent(dm)
	if dm.Channel != "alice" {
		t.Errorf("dm channel = %q, want sender", dm.Channel)
	}
	if dm.Prefix == nil || *dm.Prefix != "" {
		t.Errorf("dm prefix = %v, want stamped empty", dm.Prefix)
	}

	act := &irc.Event{Type: "action", Channel: "", Nick: "bob", Target: "test_bouncer", Text: "waves"}
	st.ProcessEvent(act)
	if act.Channel != "bob" || act.Type != "action" {
		t.Errorf("dm action = %+v", act)
	}

	chanMsg := &irc.Event{Type: "privmsg", Channel: "#test_chan", Nick: "alice", Target: "#test_chan", Text: "hi all"}
	st.ProcessEvent(chanMsg)
	if chanMsg.Channel != "#test_chan" {
		t.Errorf("channel msg channel = %q", chanMsg.Channel)
	}
	if chanMsg.Prefix == nil || *chanMsg.Prefix != "@" {
		t.Errorf("op prefix = %v, want @", chanMsg.Prefix)
	}

	notice := &irc.Event{Type: "notice", Channel: "", Nick: "NickServ", Target: "test_bouncer", Text: "identified"}
	st.ProcessEvent(notice)
	if notice.Channel != "" {
		t.Errorf("notice dm tagged %q; service notices must not open conversations", notice.Channel)
	}

	// system lines carry no prefix stamp.
	join := &irc.Event{Type: "join", Channel: "#test_chan", Nick: "carol", Target: "#test_chan"}
	if !st.ProcessEvent(join) {
		t.Error("join should report membership change")
	}
	if join.Prefix != nil {
		t.Errorf("join prefix stamped %q, want nil", *join.Prefix)
	}
}

// f23: topic tracking for conversation shape; kv snapshot unchanged.
func TestTopicTracking(t *testing.T) {
	s := New("oz")
	s.ApplyEvent(&irc.Event{Type: "topic", Channel: "#tcpdirect", Text: "welcome in"})
	if got := s.Topic("#tcpdirect"); got != "welcome in" {
		t.Fatalf("topic %q", got)
	}
	s.Add("#tcpdirect", "alice", nil)
	s.Clear("#tcpdirect")
	if got := s.Topic("#tcpdirect"); got != "" {
		t.Fatalf("topic after clear %q", got)
	}
}
