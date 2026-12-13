// f3 inbound events: translated from go/tests/spec/bouncer-port.ptest
// and tests/test_irc_parser.py. python live behavior wins.
package irc

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func mustParse(t *testing.T, line string) *Event {
	t.Helper()
	ev := ParseLine(line)
	if ev == nil {
		t.Fatalf("ParseLine(%q) = nil, want event", line)
	}
	return ev
}

func TestParsePrivmsg(t *testing.T) {
	ev := mustParse(t, ":Alice!alice@gateway/vpn PRIVMSG #channel :Hello everyone!")
	if ev.Type != "privmsg" || ev.Nick != "Alice" || ev.Channel != "#channel" ||
		ev.Target != "#channel" || ev.Text != "Hello everyone!" {
		t.Errorf("got %+v", ev)
	}
	if ev.ID == "" || ev.TS <= 0 {
		t.Errorf("id/ts not stamped: %+v", ev)
	}
	if ev.Raw != ":Alice!alice@gateway/vpn PRIVMSG #channel :Hello everyone!" {
		t.Errorf("raw = %q", ev.Raw)
	}
}

func TestParseCTCPAction(t *testing.T) {
	ev := mustParse(t, ":Bob!bob@host PRIVMSG #channel :\x01ACTION jumps around\x01")
	if ev.Type != "action" || ev.Nick != "Bob" || ev.Channel != "#channel" || ev.Text != "jumps around" {
		t.Errorf("got %+v", ev)
	}
}

func TestParseNotice(t *testing.T) {
	ev := mustParse(t, ":NickServ!services@services.irc.net NOTICE Bob :This nickname is registered.")
	if ev.Type != "notice" || ev.Nick != "NickServ" || ev.Target != "Bob" ||
		ev.Channel != "" || ev.Text != "This nickname is registered." {
		t.Errorf("got %+v", ev)
	}
}

func TestParseJoinPartQuit(t *testing.T) {
	j := mustParse(t, ":Charlie!charlie@host JOIN :#room")
	if j.Type != "join" || j.Channel != "#room" || j.Nick != "Charlie" || j.Target != "#room" || j.Text != "" {
		t.Errorf("join got %+v", j)
	}
	p := mustParse(t, ":Charlie!charlie@host PART #room :Gotta go")
	if p.Type != "part" || p.Channel != "#room" || p.Text != "Gotta go" {
		t.Errorf("part got %+v", p)
	}
	q := mustParse(t, ":Charlie!charlie@host QUIT :Ping timeout: 120 seconds")
	if q.Type != "quit" || q.Nick != "Charlie" || q.Channel != "" || q.Target != "" ||
		q.Text != "Ping timeout: 120 seconds" {
		t.Errorf("quit got %+v", q)
	}
}

func TestParseNickTopicMode332(t *testing.T) {
	n := mustParse(t, ":OldNick!user@host NICK :NewNick")
	if n.Type != "nick" || n.Nick != "OldNick" || n.Target != "NewNick" || n.Text != "NewNick" {
		t.Errorf("nick got %+v", n)
	}
	tp := mustParse(t, ":Admin!admin@host TOPIC #lobby :Welcome to the lounge!")
	if tp.Type != "topic" || tp.Channel != "#lobby" || tp.Text != "Welcome to the lounge!" {
		t.Errorf("topic got %+v", tp)
	}
	r := mustParse(t, ":irc.server.com 332 Bouncer #lobby :Server topic message")
	if r.Type != "topic" || r.Channel != "#lobby" || r.Nick != "irc.server.com" ||
		r.Text != "Server topic message" {
		t.Errorf("332 got %+v", r)
	}
	m := mustParse(t, ":Admin!admin@host MODE #lobby +o User1")
	if m.Type != "mode" || m.Channel != "#lobby" || m.Text != "+o User1" {
		t.Errorf("mode got %+v", m)
	}
}

func TestParseKickAndNames(t *testing.T) {
	k := mustParse(t, ":Admin!admin@host KICK #lobby Spammer :no spam here")
	if k.Type != "kick" || k.Channel != "#lobby" || k.Nick != "Admin" ||
		k.Target != "Spammer" || k.Text != "no spam here" || k.Extra["victim"] != "Spammer" {
		t.Errorf("kick got %+v extra=%v", k, k.Extra)
	}
	n := mustParse(t, ":irc.server.com 353 Bouncer = #lobby :@Alice +Bob Carol")
	if n.Type != "names" || n.Channel != "#lobby" || n.Nick != "" {
		t.Errorf("353 got %+v", n)
	}
	if got := n.Extra["names"]; !reflect.DeepEqual(got, []string{"@Alice", "+Bob", "Carol"}) {
		t.Errorf("353 names = %#v", got)
	}
	e := mustParse(t, ":irc.server.com 366 Bouncer #lobby :End of /NAMES list")
	if e.Type != "names_end" || e.Channel != "#lobby" || e.Nick != "" {
		t.Errorf("366 got %+v", e)
	}
}

// ptest f3: leading whitespace and irc formatting bytes preserved verbatim.
func TestParsePreservesWhitespaceAndFormatting(t *testing.T) {
	// text after " :" is verbatim: the extra leading spaces survive.
	ev := mustParse(t, ":alice!a@h PRIVMSG #c :   indented  art")
	if ev.Text != "   indented  art" {
		t.Errorf("text = %q, want leading spaces preserved", ev.Text)
	}
	// bold/color/reverse formatting bytes ride through untouched.
	ev = mustParse(t, ":alice!a@h PRIVMSG #c :\x02\x0304,01red\x0f plain")
	if ev.Text != "\x02\x0304,01red\x0f plain" {
		t.Errorf("text = %q, want formatting bytes preserved", ev.Text)
	}
	// ansi escapes too (art lines depend on this).
	ev = mustParse(t, ":alice!a@h PRIVMSG #c :\x1b[31mansi\x1b[0m")
	if ev.Text != "\x1b[31mansi\x1b[0m" {
		t.Errorf("text = %q", ev.Text)
	}
}

func TestParseDMHasNoChannel(t *testing.T) {
	ev := mustParse(t, ":alice!a@h PRIVMSG bouncer_bot :hi there")
	if ev.Channel != "" || ev.Target != "bouncer_bot" {
		t.Errorf("dm got %+v", ev)
	}
	// channel prefixes #, &, !, + all count as channels (python tuple).
	for _, ch := range []string{"#c", "&c", "!c", "+c"} {
		ev = mustParse(t, ":alice!a@h PRIVMSG "+ch+" :hi")
		if ev.Channel != ch {
			t.Errorf("channel %q parsed as %q", ch, ev.Channel)
		}
	}
}

func TestParseNilCases(t *testing.T) {
	for _, line := range []string{
		"",
		"\r\n",
		":irc.server.com 001 bouncer :Welcome", // welcome is not an event
		"PING :token",
		":alice!a@h PRIVMSG #onlytarget", // missing text arg
		":alice!a@h FROBNICATE #c :x",
	} {
		if ev := ParseLine(line); ev != nil {
			t.Errorf("ParseLine(%q) = %+v, want nil", line, ev)
		}
	}
}

// to_dict shape: flat fields always, extra only when non-empty,
// raw never serialized.
func TestEventJSONShape(t *testing.T) {
	ev := mustParse(t, ":Alice!a@h PRIVMSG #c :hi")
	ev.ID, ev.TS = "fixed-id", 1234.5
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"fixed-id","ts":1234.5,"type":"privmsg","channel":"#c","nick":"Alice","target":"#c","text":"hi"}`
	if string(b) != want {
		t.Errorf("json = %s\nwant %s", b, want)
	}
	k := mustParse(t, ":Admin!a@h KICK #c Spammer :bye")
	k.ID, k.TS = "k1", 1
	b, _ = json.Marshal(k)
	if !strings.Contains(string(b), `"extra":{"victim":"Spammer"}`) {
		t.Errorf("kick json = %s", b)
	}
	if strings.Contains(string(b), "raw") {
		t.Errorf("raw leaked into json: %s", b)
	}
}
