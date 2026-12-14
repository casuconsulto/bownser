package daemon

import (
	"testing"

	"github.com/ozmos343/bownser/go/internal/config"
)

func TestAPIConversationsNamespaced(t *testing.T) {
	d := New(Options{Config: config.Config{
		IRCNick: "oz", IRCServer: "irc.example",
		IRCChannels: []string{"#tcpdirect"},
	}})
	convs := d.Conversations()
	if len(convs) != 1 || convs[0].ID != "irc:irc.example:#tcpdirect" {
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
