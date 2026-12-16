package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeUsers(t *testing.T, content string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "users.json")
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadUsersFile(t *testing.T) {
	path := writeUsers(t, `{"users":[
	  {"name":"tacitus","enabled":false,"api_token":"tok-t",
	   "servers":[{"host":"ircd.chat","nick":"tacitus",
	     "sasl_user":"tacitus","sasl_pass":"secret",
	     "channels":["#hardchats-test","#tcpdirect","#casuconsulto"]}]}
	]}`, 0o600)
	users, err := LoadUsersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 || users[0].Name != "tacitus" || users[0].Enabled() {
		t.Fatalf("users wrong: %+v", users)
	}
	srv := users[0].Servers[0]
	if srv.Name != "ircd.chat" || srv.Port != 6697 || !srv.TLSEnabled() ||
		srv.User != "tacitus" || len(srv.Channels) != 3 {
		t.Fatalf("server defaults wrong: %+v", srv)
	}
}

func TestLoadUsersFileRefusesLoosePerms(t *testing.T) {
	path := writeUsers(t, `{"users":[{"name":"tacitus","servers":[]}]}`, 0o644)
	if _, err := LoadUsersFile(path); err == nil {
		t.Fatal("loose-perm users file accepted")
	}
}

func TestLoadUsersFileValidation(t *testing.T) {
	for _, content := range []string{
		`{"users":[{"name":"Bad Name","servers":[]}]}`,
		`{"users":[{"name":"oz","servers":[]},{"name":"oz","servers":[]}]}`,
		`{"users":[{"name":"tacitus","servers":[{"host":"h","nick":"n"},{"host":"h","nick":"n2"}]}]}`,
		`{"users":[{"name":"tacitus","servers":[{"nick":"n"}]}]}`,
		`not json`,
	} {
		path := writeUsers(t, content, 0o600)
		if _, err := LoadUsersFile(path); err == nil {
			t.Errorf("invalid users file accepted: %s", content)
		}
	}
}

func TestFromEnvUsersAndLedger(t *testing.T) {
	path := writeUsers(t, `{"users":[{"name":"tacitus","enabled":false,
		"servers":[{"host":"ircd.chat","nick":"tacitus","channels":["#hardchats-test"]}]}]}`, 0o600)
	cfg := FromEnv(filepath.Join(t.TempDir(), "no.env"), lookupFrom(map[string]string{
		"BOWNSER_USERS_FILE":       path,
		"BOWNSER_LEDGER_MAX_BYTES": "12345",
	}))
	if len(cfg.Users) != 1 || cfg.UsersLoadErr != "" {
		t.Fatalf("users not loaded: %+v err=%q", cfg.Users, cfg.UsersLoadErr)
	}
	if cfg.PrimaryUser != "oz" || cfg.LedgerMaxBytes != 12345 {
		t.Fatalf("primary/ledger wrong: %q %d", cfg.PrimaryUser, cfg.LedgerMaxBytes)
	}
	// loose perms: error recorded, users empty, legacy config intact
	loose := writeUsers(t, `{"users":[]}`, 0o664)
	cfg = FromEnv(filepath.Join(t.TempDir(), "no.env"), lookupFrom(map[string]string{
		"BOWNSER_USERS_FILE": loose,
	}))
	if cfg.UsersLoadErr == "" || len(cfg.Users) != 0 || cfg.IRCServer == "" {
		t.Fatalf("loose users file handling wrong: err=%q users=%v", cfg.UsersLoadErr, cfg.Users)
	}
}
