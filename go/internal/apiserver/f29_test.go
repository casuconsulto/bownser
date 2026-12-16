package apiserver

// f29 drive api gaps (ptest tacitus-drive): REST join/part scoped
// to the acting user, oz-held kill switch endpoint, per-user
// send/control flood caps.

import (
	"errors"
	"testing"
)

func f29Server(t *testing.T) (*Server, *[]Command, *[][3]any) {
	t.Helper()
	var cmds []Command
	var states [][3]any
	s := New(Options{
		PasscodeHash: hashOf("hunter2"),
		Secret:       "test-secret",
		MachineToken: "machine-tok",
		UserTokens:   map[string]string{"tacitus": "tacitus-tok"},
		DefaultUser:  "oz", DefaultServer: "ircd.chat", AdminUsers: []string{"oz"}, MCPUser: "oz",
		KnownUsers: []string{"oz", "tacitus"},
		State:      fakeUserState{},
		OnCommand: func(cmd Command) error {
			cmds = append(cmds, cmd)
			return nil
		},
		OnUserState: func(actor, user string, enabled bool) error {
			states = append(states, [3]any{actor, user, enabled})
			if user == "nobody" {
				return ErrUnknownUser
			}
			return nil
		},
		SendLimitPerMinute:    3,
		ControlLimitPerMinute: 2,
	})
	return s, &cmds, &states
}

func TestF29JoinPartEndpoints(t *testing.T) {
	s, cmds, _ := f29Server(t)
	oz := ozToken(t, s)
	conv := "irc:tacitus:ircd.chat:#hardchats-test"
	code, _ := doReq(t, s, "POST", "/join", "tacitus-tok",
		`{"conversation":"`+conv+`"}`)
	if code != 200 || len(*cmds) != 1 || (*cmds)[0].Type != "control" ||
		(*cmds)[0].Action != "join" || (*cmds)[0].User != "tacitus" ||
		(*cmds)[0].Source != "api" {
		t.Fatalf("tacitus join code=%d cmds=%+v", code, *cmds)
	}
	code, _ = doReq(t, s, "POST", "/part", "tacitus-tok",
		`{"conversation":"`+conv+`","reason":"proof done"}`)
	if code != 200 || len(*cmds) != 2 || (*cmds)[1].Action != "part" ||
		(*cmds)[1].Text != "proof done" {
		t.Fatalf("tacitus part code=%d cmds=%+v", code, *cmds)
	}
	// isolation: oz cannot join/part as tacitus, tacitus cannot as oz
	if code, _ := doReq(t, s, "POST", "/join", oz,
		`{"conversation":"`+conv+`"}`); code != 403 {
		t.Errorf("oz join as tacitus = %d, want 403", code)
	}
	if code, _ := doReq(t, s, "POST", "/part", "tacitus-tok",
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect"}`); code != 403 {
		t.Errorf("tacitus part as oz = %d, want 403", code)
	}
	if code, _ := doReq(t, s, "POST", "/join", "", `{"conversation":"x"}`); code != 401 {
		t.Errorf("unauthed join = %d, want 401", code)
	}
	if code, _ := doReq(t, s, "POST", "/join", "tacitus-tok", `{}`); code != 400 {
		t.Errorf("join without conversation = %d, want 400", code)
	}
}

func TestF29KillSwitchEndpoint(t *testing.T) {
	s, _, states := f29Server(t)
	oz := ozToken(t, s)
	// oz holds the switch
	code, body := doReq(t, s, "POST", "/user-state", oz,
		`{"user":"tacitus","enabled":false}`)
	if code != 200 || body["user"] != "tacitus" || body["enabled"] != false {
		t.Fatalf("oz disable code=%d body=%v", code, body)
	}
	if len(*states) != 1 || (*states)[0] != [3]any{"oz", "tacitus", false} {
		t.Fatalf("states=%v", *states)
	}
	// machine holds it too (operator tooling)
	if code, _ := doReq(t, s, "POST", "/user-state", "machine-tok",
		`{"user":"tacitus","enabled":true}`); code != 200 {
		t.Errorf("machine enable = %d, want 200", code)
	}
	// tacitus cannot flip anyone, including himself back on
	if code, _ := doReq(t, s, "POST", "/user-state", "tacitus-tok",
		`{"user":"tacitus","enabled":true}`); code != 403 {
		t.Errorf("tacitus self-enable = %d, want 403", code)
	}
	if code, _ := doReq(t, s, "POST", "/user-state", "", `{"user":"tacitus","enabled":false}`); code != 401 {
		t.Errorf("unauthed user-state = %d, want 401", code)
	}
	if code, _ := doReq(t, s, "POST", "/user-state", oz,
		`{"user":"nobody","enabled":false}`); code != 404 {
		t.Errorf("unknown user = %d, want 404", code)
	}
	if code, _ := doReq(t, s, "POST", "/user-state", oz, `{"enabled":false}`); code != 400 {
		t.Errorf("missing user = %d, want 400", code)
	}
	// enabled must be explicit: absent is not false
	if code, _ := doReq(t, s, "POST", "/user-state", oz, `{"user":"tacitus"}`); code != 400 {
		t.Errorf("missing enabled = %d, want 400", code)
	}
}

func TestF29PerUserFloodCaps(t *testing.T) {
	s, cmds, _ := f29Server(t)
	conv := "irc:tacitus:ircd.chat:#hardchats-test"
	for i := 0; i < 3; i++ {
		if code, _ := doReq(t, s, "POST", "/send", "tacitus-tok",
			`{"conversation":"`+conv+`","text":"hi"}`); code != 200 {
			t.Fatalf("send %d code=%d, want 200", i, code)
		}
	}
	code, body := doReq(t, s, "POST", "/send", "tacitus-tok",
		`{"conversation":"`+conv+`","text":"hi"}`)
	if code != 429 || body["error"] == nil {
		t.Fatalf("4th send code=%d body=%v, want 429", code, body)
	}
	if len(*cmds) != 3 {
		t.Fatalf("capped send reached OnCommand: %d cmds", len(*cmds))
	}
	// cap is per user: oz still sends
	oz := ozToken(t, s)
	if code, _ := doReq(t, s, "POST", "/send", oz,
		`{"conversation":"irc:oz:ircd.chat:#tcpdirect","text":"hi"}`); code != 200 {
		t.Errorf("oz send after tacitus capped = %d, want 200", code)
	}
	// control cap separate + tighter
	for i := 0; i < 2; i++ {
		if code, _ := doReq(t, s, "POST", "/join", "tacitus-tok",
			`{"conversation":"`+conv+`"}`); code != 200 {
			t.Fatalf("join %d code=%d, want 200", i, code)
		}
	}
	if code, _ := doReq(t, s, "POST", "/part", "tacitus-tok",
		`{"conversation":"`+conv+`"}`); code != 429 {
		t.Errorf("3rd control = %d, want 429", code)
	}
}

var _ = errors.Is
