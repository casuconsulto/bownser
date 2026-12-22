package daemon

import (
	"testing"

	"github.com/casuconsulto/bownser/go/internal/config"
)

func TestAPIConversationsNamespaced(t *testing.T) {
	d := New(Options{Config: config.Config{
		IRCNick: "oz", IRCServer: "irc.example",
		IRCChannels: []string{"#tcpdirect"},
	}})
	convs := d.Conversations()
	if len(convs) != 1 || convs[0].ID != "irc:oz:irc.example:#tcpdirect" {
		t.Fatalf("conversations %+v", convs)
	}
	if st := d.Status(); st.Nick != "oz" || st.Server != "irc.example" {
		t.Fatalf("status %+v", st)
	}
}

func TestAPIListenerDefaultOff(t *testing.T) {
	cfg := config.FromEnv("/nonexistent/.env", func(string) (string, bool) { return "", false })
	if cfg.APIListenAddr != "" {
		t.Fatalf("api listen default %q, want off", cfg.APIListenAddr)
	}
}

// f23: users snapshot-on-request + version wiring + topic.
func TestAPIUsersAndVersionAndTopic(t *testing.T) {
	d := New(Options{
		Config: config.Config{
			IRCNick: "oz", IRCServer: "irc.example",
			IRCChannels: []string{"#tcpdirect"},
		},
		Version: "bownser abc1234",
	})
	if st := d.Status(); st.Version != "bownser abc1234" {
		t.Fatalf("status version %q", st.Version)
	}
	d.state.Add("#tcpdirect", "sniff", map[byte]bool{'o': true})
	d.state.Add("#tcpdirect", "alice", nil)
	users, ok := d.Users("irc:irc.example:#tcpdirect")
	if !ok || len(users) != 2 || users[0].Nick != "sniff" || users[0].Prefix != "@" {
		t.Fatalf("users %+v ok=%v", users, ok)
	}
	if _, ok := d.Users("irc:irc.example:#nope"); ok {
		t.Fatal("unknown channel reported found")
	}
	if _, ok := d.Users("irc:other.example:#tcpdirect"); ok {
		t.Fatal("wrong server reported found")
	}
	dm, ok := d.Users("irc:irc.example:alice")
	if !ok || len(dm) != 1 || dm[0].Nick != "alice" {
		t.Fatalf("dm users %+v ok=%v", dm, ok)
	}
	// configured channel with no membership yet: found, empty
	d2 := New(Options{Config: config.Config{
		IRCNick: "oz", IRCServer: "irc.example",
		IRCChannels: []string{"#empty"},
	}})
	if users, ok := d2.Users("irc:irc.example:#empty"); !ok || len(users) != 0 {
		t.Fatalf("empty configured channel users=%v ok=%v", users, ok)
	}
}
