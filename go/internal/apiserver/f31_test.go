// f31 oz read-only view of tacitus (ptest mention-wake): oz
// reads tacitus conversations/status/history, never sends as
// him; tacitus still cannot read oz.
package apiserver

import "testing"

func TestF31OzReadsTacitusReadOnly(t *testing.T) {
	s, cmds := f27Server(t)
	oz := ozToken(t, s)

	// conversation list + channels + status for the viewed user
	code, body := doReq(t, s, "GET", "/conversations?user=tacitus", oz, "")
	convs, _ := body["conversations"].([]any)
	if code != 200 || len(convs) != 1 ||
		convs[0].(map[string]any)["user"] != "tacitus" {
		t.Fatalf("oz view tacitus conversations code=%d body=%v", code, body)
	}
	if body["view_user"] != "tacitus" {
		t.Fatalf("view_user missing: %v", body)
	}
	code, body = doReq(t, s, "GET", "/channels?user=tacitus", oz, "")
	if code != 200 || len(body["channels"].([]any)) != 1 {
		t.Fatalf("oz view tacitus channels code=%d body=%v", code, body)
	}
	code, body = doReq(t, s, "GET", "/status?user=tacitus", oz, "")
	if code != 200 || body["view_user"] != "tacitus" || body["user"] != "oz" {
		t.Fatalf("oz view tacitus status code=%d body=%v", code, body)
	}
	// default (no ?user) stays oz's own list: parity
	_, body = doReq(t, s, "GET", "/conversations", oz, "")
	convs, _ = body["conversations"].([]any)
	if len(convs) != 1 || convs[0].(map[string]any)["user"] != "oz" {
		t.Fatalf("oz default conversations changed: %v", body)
	}

	// granular reads on tacitus conversations
	for _, path := range []string{
		"/users?conversation=irc:tacitus:ircd.chat:#hardchats-test",
		"/recent?conversation=irc:tacitus:ircd.chat:#hardchats-test",
		"/search?q=hi&conversation=irc:tacitus:ircd.chat:#hardchats-test",
	} {
		// history/search hit the archive backend (nil here ->
		// 503 is fine; 403 is the failure this test guards)
		code, _ := doReq(t, s, "GET", path, oz, "")
		if code == 403 || code == 401 {
			t.Errorf("oz read %s = %d, want allowed", path, code)
		}
	}
	if code, _ := doReq(t, s, "GET",
		"/history?conversation=irc:tacitus:ircd.chat:#hardchats-test", oz, ""); code == 403 {
		t.Errorf("oz history tacitus = 403, want allowed")
	}

	// writes as tacitus stay refused for oz
	for _, tc := range []struct{ path, body string }{
		{"/send", `{"conversation":"irc:tacitus:ircd.chat:#hardchats-test","text":"hi"}`},
		{"/join", `{"conversation":"irc:tacitus:ircd.chat:#elsewhere"}`},
		{"/part", `{"conversation":"irc:tacitus:ircd.chat:#hardchats-test"}`},
	} {
		if code, _ := doReq(t, s, "POST", tc.path, oz, tc.body); code != 403 {
			t.Errorf("oz POST %s as tacitus = %d, want 403", tc.path, code)
		}
	}
	if len(*cmds) != 0 {
		t.Fatalf("commands dispatched for refused writes: %+v", *cmds)
	}

	// tacitus gets no view of oz, in any shape
	for _, path := range []string{
		"/conversations?user=oz",
		"/channels?user=oz",
		"/status?user=oz",
		"/users?conversation=irc:oz:ircd.chat:#tcpdirect",
		"/recent?conversation=irc:oz:ircd.chat:#tcpdirect",
	} {
		if code, _ := doReq(t, s, "GET", path, "tacitus-tok", ""); code != 403 {
			t.Errorf("tacitus GET %s = %d, want 403", path, code)
		}
	}
	// unknown viewed user: 404, not an empty lie
	if code, _ := doReq(t, s, "GET", "/conversations?user=nobody", oz, ""); code != 404 {
		t.Errorf("oz view unknown user = %d, want 404", code)
	}
}

func TestF31PubsubReadMirrorToPrimaryOnly(t *testing.T) {
	s, _ := f27Server(t)
	// canReceive: tacitus event/users/conversations/status also
	// reach oz (read mirror); mark_read/send_state do not;
	// oz envelopes never reach tacitus.
	for _, tc := range []struct {
		user, target, typ string
		want              bool
	}{
		{"oz", "tacitus", "event", true},
		{"oz", "tacitus", "users", true},
		{"oz", "tacitus", "conversations", true},
		{"oz", "tacitus", "status", true},
		{"oz", "tacitus", "mark_read", false},
		{"oz", "tacitus", "send_state", false},
		{"tacitus", "oz", "event", false},
		{"tacitus", "tacitus", "event", true},
		{"oz", "oz", "event", true},
		{"machine", "tacitus", "mark_read", true},
		{"oz", "", "event", true},
	} {
		if got := s.canReceive(tc.user, envelope{Type: tc.typ, target: tc.target}); got != tc.want {
			t.Errorf("canReceive(%s, %s/%s) = %v, want %v",
				tc.user, tc.target, tc.typ, got, tc.want)
		}
	}
}
