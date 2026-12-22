package daemon

// session unification: oz's account is a normal users-file
// account — join/part persistence, kill switch, admin role,
// and kv_bridge all behave by config value, not session kind.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/casuconsulto/bownser/go/internal/config"
)

func accountsDaemon(t *testing.T) (*Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	usersPath := filepath.Join(dir, "users.json")
	content := `{"users":[
		{"name":"oz","admin":true,"kv_bridge":true,
		 "servers":[{"name":"ircd.chat","host":"127.0.0.1","port":1,
		   "tls":false,"nick":"oz","user":"oz","realname":"oz",
		   "strict_nick":false,"log_dir":"` + dir + `",
		   "channels":["#tcpdirect"]}]},
		{"name":"tacitus","api_token":"tacitus-tok",
		 "servers":[{"name":"ircd.chat","host":"127.0.0.1","port":1,
		   "tls":false,"nick":"tacitus","user":"tacitus",
		   "realname":"tacitus","channels":["#hardchats-test"]}]}
	]}`
	if err := os.WriteFile(usersPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := config.LoadUsersFile(usersPath)
	if err != nil {
		t.Fatal(err)
	}
	d, _, _ := daemonInDir(t, dir, func(cfg *config.Config) {
		cfg.Users = users
		cfg.UsersFile = usersPath
	})
	return d, usersPath
}

func TestOzAccountJoinPartPersists(t *testing.T) {
	d, usersPath := accountsDaemon(t)
	oz := d.sessionFor("oz", "ircd.chat")
	if oz == nil {
		t.Fatal("no oz session")
	}
	if _, err := oz.executeControl("m1", "#casuconsulto", "join", "", "oz"); err != nil {
		t.Fatal(err)
	}
	users, err := config.LoadUsersFile(usersPath)
	if err != nil {
		t.Fatal(err)
	}
	chans := users[0].Servers[0].Channels
	if len(chans) != 2 || chans[1] != "#casuconsulto" {
		t.Fatalf("oz join not persisted: %v", chans)
	}
	if _, err := oz.executeControl("m2", "#casuconsulto", "part", "", "oz"); err != nil {
		t.Fatal(err)
	}
	users, _ = config.LoadUsersFile(usersPath)
	if len(users[0].Servers[0].Channels) != 1 {
		t.Fatalf("oz part not persisted: %v", users[0].Servers[0].Channels)
	}
	// admin/kv_bridge/strict_nick come from config values
	if !oz.account.Admin || !oz.kvBridge() {
		t.Fatalf("oz flags lost: %+v", oz.account)
	}
	if oz.serverCfg.StrictNickEnabled() {
		t.Fatal("strict_nick=false not honored")
	}
	tac := d.sessionFor("tacitus", "ircd.chat")
	if tac == nil || tac.account.Admin || tac.kvBridge() {
		t.Fatalf("tacitus flags wrong: %+v", tac)
	}
	if !tac.serverCfg.StrictNickEnabled() {
		t.Fatal("strict_nick default should be true")
	}
}

func TestKillSwitchAdminRole(t *testing.T) {
	d, _ := accountsDaemon(t)
	// non-admin cannot flip anyone
	if err := d.SetUserEnabled("tacitus", "oz", false); err == nil {
		t.Fatal("non-admin flip accepted")
	}
	// admin cannot flip itself
	if err := d.SetUserEnabled("oz", "oz", false); err == nil {
		t.Fatal("admin self-flip accepted")
	}
	// admin flips tacitus; machine flips oz (admin is a role,
	// not an exemption)
	if err := d.SetUserEnabled("oz", "tacitus", false); err != nil {
		t.Fatal(err)
	}
	if d.sessionFor("tacitus", "ircd.chat").enabled() {
		t.Fatal("tacitus still enabled")
	}
	if err := d.SetUserEnabled("machine", "oz", false); err != nil {
		t.Fatal(err)
	}
	if d.sessionFor("oz", "ircd.chat").enabled() {
		t.Fatal("oz still enabled after machine flip")
	}
	if err := d.SetUserEnabled("machine", "oz", true); err != nil {
		t.Fatal(err)
	}
}

func TestLegacySynthesizedSessionPersistsRuntime(t *testing.T) {
	dir := t.TempDir()
	usersPath := filepath.Join(dir, "users.json")
	content := `{"users":[{"name":"tacitus",
		"servers":[{"name":"ircd.chat","host":"127.0.0.1","port":1,
		  "tls":false,"nick":"tacitus","user":"tacitus",
		  "realname":"tacitus","channels":["#hardchats-test"]}]}]}`
	if err := os.WriteFile(usersPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := config.LoadUsersFile(usersPath)
	if err != nil {
		t.Fatal(err)
	}
	d, _, _ := daemonInDir(t, dir, func(cfg *config.Config) {
		cfg.IRCServer = "ircd.chat"
		cfg.IRCPort = 1
		cfg.IRCNick = "oz"
		cfg.IRCChannels = []string{"#tcpdirect"}
		cfg.Users = users
		cfg.UsersFile = usersPath
	})
	oz := d.sessionFor("oz", "ircd.chat")
	if oz == nil {
		t.Fatal("no synthesized oz session")
	}
	if !oz.account.Admin || !oz.kvBridge() {
		t.Fatalf("synthesized flags wrong: %+v", oz.account)
	}
	// join updates runtime set even before file migration
	if _, err := oz.executeControl("m1", "#casuconsulto", "join", "", "oz"); err != nil {
		t.Fatal(err)
	}
	if !containsString(oz.cfg.IRCChannels, "#casuconsulto") {
		t.Fatalf("runtime channels not updated: %v", oz.cfg.IRCChannels)
	}
	// legacy conversation id resolves to oz session
	sess, channel, err := d.resolveConversation("irc:ircd.chat:#tcpdirect")
	if err != nil || sess != oz || channel != "#tcpdirect" {
		t.Fatalf("legacy id resolve: sess=%v channel=%q err=%v", sess, channel, err)
	}
}
