package config

// account resolution: the users file is the account list.
// legacy flat env irc keys synthesize one account (named by
// BOWNSER_PRIMARY_USER, default oz) only when that account is
// absent from the file; when present, the file wins and the
// legacy keys are ignored. env-referenced secrets resolve
// against the same env/.env lookup FromEnv used.

func boolPtr(b bool) *bool { return &b }

// LegacyAccountName is the account legacy env keys synthesize
// and legacy conversation ids resolve to, absent an explicit
// BOWNSER_DEFAULT_USER.
func (c Config) LegacyAccountName() string {
	if c.PrimaryUser != "" {
		return c.PrimaryUser
	}
	return "oz"
}

// DefaultAccountName names the account legacy conversation ids
// and default auth targets resolve to.
func (c Config) DefaultAccountName() string {
	if c.DefaultUser != "" {
		return c.DefaultUser
	}
	return c.LegacyAccountName()
}

// SessionAccountName is the account legacy deck session
// tokens (no user claim) act as: explicit config, else first
// admin, else default account.
func (c Config) SessionAccountName() string {
	if c.SessionUser != "" {
		return c.SessionUser
	}
	for _, u := range c.Accounts() {
		if u.Admin {
			return u.Name
		}
	}
	return c.DefaultAccountName()
}

// MCPAccountName is the account the mcp token acts as.
func (c Config) MCPAccountName() string {
	if c.MCPUser != "" {
		return c.MCPUser
	}
	return c.SessionAccountName()
}

// IsAdmin reports whether the named account holds the admin
// role. a synthesized legacy account is admin (it is the
// pre-migration operator account).
func (c Config) IsAdmin(name string) bool {
	for _, u := range c.Accounts() {
		if u.Name == name {
			return u.Admin
		}
	}
	return false
}

// Accounts returns the resolved account list: users-file
// accounts with env-referenced secrets resolved, plus the
// synthesized legacy account when migration conditions hold.
// order: file order, synthesized account first (it was user
// one; ordering is cosmetic but stable).
func (c Config) Accounts() []UserConfig {
	lookup := c.envLookup
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	resolve := func(literal, envName string) string {
		if literal != "" {
			return literal
		}
		if envName != "" {
			if v, ok := lookup(envName); ok {
				return v
			}
		}
		return ""
	}
	out := make([]UserConfig, 0, len(c.Users)+1)
	legacyName := c.LegacyAccountName()
	haveLegacy := false
	for _, u := range c.Users {
		if u.Name == legacyName {
			haveLegacy = true
		}
		u.APIToken = resolve(u.APIToken, u.APITokenEnv)
		servers := make([]ServerConfig, len(u.Servers))
		for i, s := range u.Servers {
			s.SASLPass = resolve(s.SASLPass, s.SASLPassEnv)
			s.NickServPass = resolve(s.NickServPass, s.NickServPassEnv)
			servers[i] = s
		}
		u.Servers = servers
		out = append(out, u)
	}
	if !haveLegacy && c.legacyIRCConfigured() {
		legacy := UserConfig{
			Name:     legacyName,
			Admin:    true,
			KVBridge: true,
			Servers: []ServerConfig{{
				Name:       c.IRCServer,
				Host:       c.IRCServer,
				Port:       c.IRCPort,
				TLS:        boolPtr(c.IRCTLS),
				Nick:       c.IRCNick,
				User:       c.IRCUser,
				Realname:   c.IRCRealname,
				SASLUser:   c.IRCSASLUser,
				SASLPass:   c.IRCSASLPass,
				StrictNick: boolPtr(false),
				LogDir:     c.LogDir,
				Channels:   append([]string(nil), c.IRCChannels...),
			}},
		}
		out = append([]UserConfig{legacy}, out...)
	}
	return out
}

// legacyIRCConfigured: legacy synthesis happens when flat env
// irc keys were actually present (FromEnv records it), or when
// a Config was built directly with irc fields set (tests,
// embedded use). an all-zero Config synthesizes nothing.
func (c Config) legacyIRCConfigured() bool {
	if c.fromEnv {
		return c.LegacyIRC
	}
	return c.IRCServer != "" && c.IRCNick != ""
}

// LegacySynthesized reports whether Accounts() includes the
// synthesized legacy account (for startup logging).
func (c Config) LegacySynthesized() bool {
	if !c.legacyIRCConfigured() {
		return false
	}
	for _, u := range c.Users {
		if u.Name == c.LegacyAccountName() {
			return false
		}
	}
	return true
}
