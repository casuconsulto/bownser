package daemon

// f28/f29: kill switch runtime + persistence, join/part channel
// persistence for child users, child history/search from the
// ndjson namespace (f27 returned empty pages).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/config"
)

func f29Daemon(t *testing.T, tacitusEnabled bool) (*Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	usersPath := filepath.Join(dir, "users.json")
	enabled := "false"
	if tacitusEnabled {
		enabled = "true"
	}
	content := `{"users":[{"name":"tacitus","enabled":` + enabled + `,
		"api_token":"tacitus-tok",
		"servers":[{"name":"ircd.chat","host":"127.0.0.1","port":1,
		  "tls":false,"nick":"tacitus","user":"tacitus",
		  "realname":"tacitus","sasl_user":"tacitus","sasl_pass":"x",
		  "channels":["#hardchats-test"]}]}]}`
	if err := os.WriteFile(usersPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := config.LoadUsersFile(usersPath)
	if err != nil {
		t.Fatal(err)
	}
	d, _, _ := daemonInDir(t, dir, func(cfg *config.Config) {
		cfg.IRCServer = "127.0.0.1"
		cfg.IRCPort = 1
		cfg.IRCNick = "oz"
		cfg.IRCChannels = []string{"#tcpdirect"}
		cfg.Users = users
		cfg.UsersFile = usersPath
	})
	return d, usersPath
}

func tacitusSession(t *testing.T, d *Daemon) *Daemon {
	t.Helper()
	sess := d.sessionFor("tacitus", "ircd.chat")
	if sess == nil {
		t.Fatal("no tacitus session")
	}
	return sess
}

func TestF29KillSwitchRuntimeAndPersistence(t *testing.T) {
	d, usersPath := f29Daemon(t, false)
	d.Start()
	defer d.Stop()
	sess := tacitusSession(t, d)
	if sess.enabled() {
		t.Fatal("tacitus enabled at boot despite enabled=false")
	}
	// tacitus cannot flip himself; oz + machine can
	if err := d.SetUserEnabled("tacitus", "tacitus", true); err == nil {
		t.Fatal("tacitus self-enable accepted")
	}
	if err := d.SetUserEnabled("oz", "tacitus", true); err != nil {
		t.Fatal(err)
	}
	if !sess.enabled() {
		t.Fatal("enable did not flip runtime state")
	}
	users, err := config.LoadUsersFile(usersPath)
	if err != nil || !users[0].Enabled() {
		t.Fatalf("enable not persisted: %v %+v", err, users)
	}
	if err := d.SetUserEnabled("machine", "tacitus", false); err != nil {
		t.Fatal(err)
	}
	if sess.enabled() {
		t.Fatal("disable did not flip runtime state")
	}
	users, err = config.LoadUsersFile(usersPath)
	if err != nil || users[0].Enabled() {
		t.Fatalf("disable not persisted: %v %+v", err, users)
	}
	// config retained through the flip: token + channels intact
	if users[0].APIToken != "tacitus-tok" ||
		len(users[0].Servers[0].Channels) != 1 {
		t.Fatalf("config not retained: %+v", users[0])
	}
	// primary + unknown refused
	if err := d.SetUserEnabled("oz", "oz", false); err == nil {
		t.Fatal("disabling primary accepted")
	}
	if err := d.SetUserEnabled("oz", "nobody", false); err == nil {
		t.Fatal("unknown user accepted")
	}
	// idempotent
	if err := d.SetUserEnabled("oz", "tacitus", false); err != nil {
		t.Fatal(err)
	}
}

func TestF29JoinPartPersistChannels(t *testing.T) {
	d, usersPath := f29Daemon(t, true)
	sess := tacitusSession(t, d)
	if _, err := sess.executeControl("m1", "#tcpdirect", "join", "", "tacitus"); err != nil {
		t.Fatal(err)
	}
	users, err := config.LoadUsersFile(usersPath)
	if err != nil {
		t.Fatal(err)
	}
	chans := users[0].Servers[0].Channels
	if len(chans) != 2 || chans[1] != "#tcpdirect" {
		t.Fatalf("join not persisted: %v", chans)
	}
	if !containsString(sess.cfg.IRCChannels, "#tcpdirect") {
		t.Fatalf("runtime channels not updated: %v", sess.cfg.IRCChannels)
	}
	// rejoin is idempotent, no duplicate
	if _, err := sess.executeControl("m2", "#tcpdirect", "join", "", "tacitus"); err != nil {
		t.Fatal(err)
	}
	users, _ = config.LoadUsersFile(usersPath)
	if len(users[0].Servers[0].Channels) != 2 {
		t.Fatalf("duplicate channel persisted: %v", users[0].Servers[0].Channels)
	}
	if _, err := sess.executeControl("m3", "#tcpdirect", "part", "", "tacitus"); err != nil {
		t.Fatal(err)
	}
	users, _ = config.LoadUsersFile(usersPath)
	if len(users[0].Servers[0].Channels) != 1 ||
		containsString(sess.cfg.IRCChannels, "#tcpdirect") {
		t.Fatalf("part not persisted: file=%v runtime=%v",
			users[0].Servers[0].Channels, sess.cfg.IRCChannels)
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestF29ChildHistoryAndSearch(t *testing.T) {
	d, _ := f29Daemon(t, true)
	sess := tacitusSession(t, d)
	// seed the child ndjson namespace the way the logger writes it
	rows := []map[string]any{
		{"id": "1", "ts": 100.0, "type": "privmsg", "channel": "#hardchats-test", "nick": "alice", "text": "hello tacitus"},
		{"id": "2", "ts": 200.0, "type": "privmsg", "channel": "#hardchats-test", "nick": "tacitus", "text": "hello alice"},
		{"id": "3", "ts": 300.0, "type": "privmsg", "channel": "#tcpdirect", "nick": "bob", "text": "elsewhere"},
		{"id": "4", "ts": 400.0, "type": "join", "channel": "#hardchats-test", "nick": "carol", "text": ""},
	}
	var sb strings.Builder
	for _, r := range rows {
		b, _ := json.Marshal(r)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	if err := os.MkdirAll(sess.cfg.LogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.cfg.LogDir, "irc-2026-12-16.ndjson"),
		[]byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	arch := daemonArchive{root: d}
	page, err := arch.History(context.Background(),
		"irc:tacitus:ircd.chat:#hardchats-test", 0, false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 3 {
		t.Fatalf("history rows = %d, want 3 (incl join): %s",
			len(page.Messages), page.Messages)
	}
	// paging: before_ts excludes newer, has_more when truncated
	page, err = arch.History(context.Background(),
		"irc:tacitus:ircd.chat:#hardchats-test", 400, true, 1)
	if err != nil || len(page.Messages) != 1 || !page.HasMore {
		t.Fatalf("paged history: %+v err=%v", page, err)
	}
	if !strings.Contains(string(page.Messages[0]), `"ts":200`) {
		t.Fatalf("paged history row = %s, want ts 200 (newest below cursor)",
			page.Messages[0])
	}
	// search: substring over text+nick, newest first, channel scoped
	page, err = arch.Search(context.Background(), apiserver.SearchPredicate{Q: "HELLO"},
		"irc:tacitus:ircd.chat:#hardchats-test", 0, false, 10)
	if err != nil || len(page.Messages) != 2 {
		t.Fatalf("search rows = %d err=%v", len(page.Messages), err)
	}
	if !strings.Contains(string(page.Messages[0]), `"ts":200`) {
		t.Fatalf("search not newest-first: %s", page.Messages[0])
	}
	// search without conversation: child namespaces included for
	// the acting user is apiserver-scoped; daemon-level unscoped
	// search stays primary-archive only, so nil client = error
	if _, err := arch.Search(context.Background(), apiserver.SearchPredicate{Q: "hello"}, "", 0, false, 10); err == nil {
		t.Fatal("unscoped search with no archive client accepted")
	}
}
