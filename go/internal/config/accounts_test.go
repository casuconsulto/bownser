package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountsLegacySynthesis(t *testing.T) {
	cfg := FromEnv(filepath.Join(t.TempDir(), "no.env"), lookupFrom(map[string]string{
		"IRC_SERVER": "ircd.chat", "IRC_NICK": "oz",
		"IRC_CHANNELS": "#tcpdirect", "IRC_SASL_USER": "oz",
	}))
	accounts := cfg.Accounts()
	if len(accounts) != 1 || accounts[0].Name != "oz" ||
		!accounts[0].Admin || !accounts[0].KVBridge {
		t.Fatalf("synthesized account wrong: %+v", accounts)
	}
	srv := accounts[0].Servers[0]
	if srv.Nick != "oz" || srv.StrictNickEnabled() ||
		len(srv.Channels) != 1 || srv.Channels[0] != "#tcpdirect" {
		t.Fatalf("synthesized server wrong: %+v", srv)
	}
	if !cfg.LegacySynthesized() || !cfg.IsAdmin("oz") ||
		cfg.PasscodeAccountName() != "oz" {
		t.Fatalf("legacy helpers wrong")
	}
}

func TestAccountsFileWinsOverLegacy(t *testing.T) {
	path := writeUsers(t, `{"users":[
	  {"name":"oz","admin":true,"kv_bridge":true,
	   "servers":[{"host":"ircd.chat","nick":"oz",
	     "sasl_user":"oz","sasl_pass_env":"IRC_SASL_PASS",
	     "strict_nick":false,
	     "channels":["#tcpdirect","#casuconsulto"]}]},
	  {"name":"tacitus","api_token_env":"TACITUS_BOWNSER_TOKEN",
	   "servers":[{"host":"ircd.chat","nick":"tacitus",
	     "channels":["#tcpdirect"]}]}
	]}`, 0o600)
	cfg := FromEnv(filepath.Join(t.TempDir(), "no.env"), lookupFrom(map[string]string{
		"BOWNSER_USERS_FILE":    path,
		"IRC_SERVER":            "ircd.chat",
		"IRC_NICK":              "oz",
		"IRC_CHANNELS":          "#tcpdirect",
		"IRC_SASL_PASS":         "from-env",
		"TACITUS_BOWNSER_TOKEN": "tok-from-env",
	}))
	accounts := cfg.Accounts()
	if len(accounts) != 2 || cfg.LegacySynthesized() {
		t.Fatalf("file account duplicated by synthesis: %+v", accounts)
	}
	oz := accounts[0]
	if len(oz.Servers[0].Channels) != 2 {
		t.Fatalf("file channels lost to env: %+v", oz.Servers[0].Channels)
	}
	if oz.Servers[0].SASLPass != "from-env" {
		t.Fatalf("sasl_pass_env not resolved")
	}
	if accounts[1].APIToken != "tok-from-env" {
		t.Fatalf("api_token_env not resolved")
	}
	if cfg.IsAdmin("tacitus") || cfg.PasscodeAccountName() != "oz" ||
		cfg.MCPAccountName() != "oz" {
		t.Fatalf("admin/passcode resolution wrong")
	}
}

func TestAccountsNoLegacyNoSynthesis(t *testing.T) {
	cfg := FromEnv(filepath.Join(t.TempDir(), "no.env"), lookupFrom(nil))
	if len(cfg.Accounts()) != 0 {
		t.Fatalf("defaults alone synthesized an account: %+v", cfg.Accounts())
	}
}

func TestUsersFileRejectsLiteralPlusEnvSecret(t *testing.T) {
	for _, content := range []string{
		`{"users":[{"name":"oz","api_token":"x","api_token_env":"Y","servers":[]}]}`,
		`{"users":[{"name":"oz","servers":[{"host":"h","sasl_pass":"x","sasl_pass_env":"Y"}]}]}`,
		`{"users":[{"name":"oz","servers":[{"host":"h","nickserv_pass":"x","nickserv_pass_env":"Y"}]}]}`,
	} {
		path := writeUsers(t, content, 0o600)
		if _, err := LoadUsersFile(path); err == nil {
			t.Errorf("literal+env secret accepted: %s", content)
		}
	}
}

func TestEnvRefSecretNotWrittenBackOnUpdate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")
	content := `{"users":[{"name":"oz","admin":true,"servers":[{"name":"ircd.chat","host":"ircd.chat","nick":"oz","sasl_user":"oz","sasl_pass_env":"IRC_SASL_PASS","channels":["#tcpdirect"]}]}]}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	err := UpdateUsersFile(path, func(users []UserConfig) error {
		users[0].Servers[0].Channels = append(users[0].Servers[0].Channels, "#casuconsulto")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"sasl_pass_env": "IRC_SASL_PASS"`) {
		t.Fatalf("env ref lost on update: %s", data)
	}
	if strings.Contains(string(data), `"sasl_pass":`) {
		t.Fatalf("resolved secret written back: %s", data)
	}
}
