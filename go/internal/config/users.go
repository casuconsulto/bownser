package config

// account config: every account is a normal entry in a json
// users file on the box, 0600, outside git — it carries irc
// credentials + per-account api tokens, or env references to
// them. a group/other-readable file is refused loudly: fail
// closed, never silently serve from a world-readable
// credential file. legacy flat env irc keys synthesize one
// account during migration (see Config.Accounts).
//
// shape:
//   {"users":[{"name":"tacitus","enabled":false,
//     "api_token":"...",
//     "servers":[{"name":"ircd.chat","host":"ircd.chat",
//       "port":6697,"tls":true,"nick":"tacitus","user":"tacitus",
//       "realname":"tacitus","sasl_user":"tacitus",
//       "sasl_pass":"...","nickserv_pass":"...",
//       "channels":["#hardchats-test"]}]}]}
//
// server "name" is the namespace segment in conversation ids
// (irc:<user>:<server>:<channel>); it defaults to host. enabled
// defaults true; enabled=false prepares config without a
// connection (f27 tacitus; f28 flips it).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var userNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

type ServerConfig struct {
	Name     string `json:"name,omitempty"`
	Host     string `json:"host"`
	Port     int    `json:"port,omitempty"`
	TLS      *bool  `json:"tls,omitempty"`
	Nick     string `json:"nick"`
	User     string `json:"user,omitempty"`
	Realname string `json:"realname,omitempty"`
	SASLUser string `json:"sasl_user,omitempty"`
	SASLPass string `json:"sasl_pass,omitempty"`
	// SASLPassEnv / NickServPassEnv name a daemon env variable
	// holding the secret, so credentials can stay in .env while
	// the account shape lives here. literal + env both set is a
	// config error. resolved by Config.Accounts.
	SASLPassEnv     string `json:"sasl_pass_env,omitempty"`
	NickServPass    string `json:"nickserv_pass,omitempty"`
	NickServPassEnv string `json:"nickserv_pass_env,omitempty"`
	// StrictNick: nil = true (no alt nick, no unidentified
	// join). false preserves alt-nick fallback per server.
	StrictNick *bool `json:"strict_nick,omitempty"`
	// LogDir overrides the session archive/ui namespace dir.
	// empty = <daemon LogDir>/users/<account>/<server>.
	LogDir   string   `json:"log_dir,omitempty"`
	Channels []string `json:"channels,omitempty"`
}

// StrictNickEnabled: strict unless explicitly disabled.
func (s ServerConfig) StrictNickEnabled() bool {
	return s.StrictNick == nil || *s.StrictNick
}

// TLSEnabled mirrors the legacy default: tls on the tls port.
func (s ServerConfig) TLSEnabled() bool {
	if s.TLS != nil {
		return *s.TLS
	}
	return s.Port == 6697
}

type UserConfig struct {
	Name string `json:"name"`
	// EnabledFlag: nil = enabled. json key "enabled".
	EnabledFlag *bool `json:"enabled,omitempty"`
	// Admin is an api authorization role (kill switch,
	// cross-account read, passcode/mcp auth target), never an
	// irc-session mechanic.
	Admin bool `json:"admin,omitempty"`
	// KVBridge opts this account into the legacy kv surfaces
	// (ingest, outbox polling, /ai shim, /np). default off.
	KVBridge    bool           `json:"kv_bridge,omitempty"`
	APIToken    string         `json:"api_token,omitempty"`
	APITokenEnv string         `json:"api_token_env,omitempty"`
	Servers     []ServerConfig `json:"servers"`
}

func (u UserConfig) Enabled() bool {
	return u.EnabledFlag == nil || *u.EnabledFlag
}

func LoadUsersFile(path string) ([]UserConfig, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("users file %s has perms %o; "+
			"it carries credentials and must be 0600",
			path, info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Users []UserConfig `json:"users"`
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("users file %s: %w", path, err)
	}
	seenUsers := map[string]bool{}
	for i := range doc.Users {
		u := &doc.Users[i]
		if !userNameRe.MatchString(u.Name) {
			return nil, fmt.Errorf("users file: bad user name %q", u.Name)
		}
		if seenUsers[u.Name] {
			return nil, fmt.Errorf("users file: duplicate user %q", u.Name)
		}
		seenUsers[u.Name] = true
		if u.APIToken != "" && u.APITokenEnv != "" {
			return nil, fmt.Errorf("users file: user %s sets both api_token and api_token_env", u.Name)
		}
		seenServers := map[string]bool{}
		for j := range u.Servers {
			s := &u.Servers[j]
			if s.Host == "" {
				return nil, fmt.Errorf("users file: user %s server %d has no host", u.Name, j)
			}
			if s.Name == "" {
				s.Name = s.Host
			}
			if strings.ContainsAny(s.Name, ": \r\n\x00") {
				return nil, fmt.Errorf("users file: bad server name %q", s.Name)
			}
			if seenServers[s.Name] {
				return nil, fmt.Errorf("users file: user %s duplicate server %q", u.Name, s.Name)
			}
			seenServers[s.Name] = true
			if s.SASLPass != "" && s.SASLPassEnv != "" {
				return nil, fmt.Errorf("users file: user %s server %s sets both sasl_pass and sasl_pass_env", u.Name, s.Name)
			}
			if s.NickServPass != "" && s.NickServPassEnv != "" {
				return nil, fmt.Errorf("users file: user %s server %s sets both nickserv_pass and nickserv_pass_env", u.Name, s.Name)
			}
			if s.Port == 0 {
				s.Port = 6697
			}
			if s.Nick == "" {
				s.Nick = u.Name
			}
			if s.User == "" {
				s.User = s.Nick
			}
			if s.Realname == "" {
				s.Realname = s.Nick
			}
			var channels []string
			for _, c := range s.Channels {
				if c = strings.TrimSpace(c); c != "" {
					channels = append(channels, c)
				}
			}
			s.Channels = channels
		}
	}
	return doc.Users, nil
}

// UpdateUsersFile is the f29 write path for the users file (kill
// switch flips, join/part channel persistence): fresh-read under
// the same 0600 refusal as load, mutate, validate by re-parsing,
// atomic temp+rename write at 0600. a mutate error leaves the
// file byte-identical. credentials in untouched fields round-trip
// through the struct, never through logs.
func UpdateUsersFile(path string, mutate func([]UserConfig) error) error {
	users, err := LoadUsersFile(path)
	if err != nil {
		return err
	}
	if err := mutate(users); err != nil {
		return err
	}
	doc := struct {
		Users []UserConfig `json:"users"`
	}{Users: users}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	// validate the exact bytes we are about to install
	tmp, err := os.CreateTemp(filepath.Dir(path), ".users-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if _, err := LoadUsersFile(tmpName); err != nil {
		return fmt.Errorf("users file update would not re-parse: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
	return nil
}
