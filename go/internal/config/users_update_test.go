package config

// f29: users-file rewrite for the kill switch + join/part channel
// persistence. fresh-read, mutate, atomic write, 0600 kept,
// credentials and untouched fields preserved.

import (
	"errors"
	"os"
	"testing"
)

func TestUpdateUsersFilePreservesAndFlips(t *testing.T) {
	path := writeUsers(t, `{"users":[
	  {"name":"tacitus","enabled":false,"api_token":"tok-t",
	   "servers":[{"host":"ircd.chat","nick":"tacitus",
	     "sasl_user":"tacitus","sasl_pass":"secret",
	     "nickserv_pass":"secret2",
	     "channels":["#hardchats-test"]}]}
	]}`, 0o600)
	err := UpdateUsersFile(path, func(users []UserConfig) error {
		if len(users) != 1 {
			t.Fatalf("users=%d", len(users))
		}
		enabled := true
		users[0].EnabledFlag = &enabled
		users[0].Servers[0].Channels = append(
			users[0].Servers[0].Channels, "#tcpdirect")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perms %o, want 600", info.Mode().Perm())
	}
	users, err := LoadUsersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	u := users[0]
	if !u.Enabled() || u.APIToken != "tok-t" ||
		u.Servers[0].SASLPass != "secret" ||
		u.Servers[0].NickServPass != "secret2" ||
		len(u.Servers[0].Channels) != 2 {
		t.Fatalf("round trip lost data: %+v", u)
	}
}

func TestUpdateUsersFileMutateErrorLeavesFile(t *testing.T) {
	path := writeUsers(t, `{"users":[{"name":"tacitus","enabled":false,
		"servers":[{"host":"ircd.chat","nick":"tacitus"}]}]}`, 0o600)
	before, _ := os.ReadFile(path)
	err := UpdateUsersFile(path, func(users []UserConfig) error {
		return errors.New("nope")
	})
	if err == nil {
		t.Fatal("mutate error swallowed")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("file rewritten despite mutate error")
	}
}

func TestUpdateUsersFileRefusesLoosePerms(t *testing.T) {
	path := writeUsers(t, `{"users":[]}`, 0o644)
	if err := UpdateUsersFile(path, func([]UserConfig) error {
		return nil
	}); err == nil {
		t.Fatal("loose-perm users file rewritten")
	}
}
