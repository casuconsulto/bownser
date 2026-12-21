// package config is f1: config parity with the python daemon.
// same env/.env keys, same defaults, same (non-)validation: the
// python loader never fails hard, bad numbers fall back to
// defaults, empty string counts as unset, os env beats .env.
// ground truth is the box source inventoried in go/INVENTORY.md.
package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config mirrors bouncer.config.BouncerConfig field for field.
type Config struct {
	IRCServer   string
	IRCPort     int
	IRCTLS      bool
	IRCNick     string
	IRCUser     string
	IRCRealname string
	IRCSASLUser string // empty = unset, as python None
	IRCSASLPass string
	IRCChannels []string

	BouncerAPIBase  string
	BouncerAPIToken string
	// f30 /ai deprecated shim rollout staging: when non-empty,
	// the shim intercepts /ai only in these channels (proof in
	// #hardchats-test before #tcpdirect); empty = everywhere.
	// BIDIPOQO_* env keys are gone with f8 (ignored if present).
	AIShimChannels []string // BOWNSER_AI_SHIM_CHANNELS, comma list

	IngestFlushMS       int
	OutboxPollMS        int
	MaxHistoryPerChan   int
	MaxIngestBufferSize int
	IRCSendDelayMS      int

	BurstDetectionEnabled bool
	BurstWindowSec        float64
	BurstMaxSize          int
	// shadow ansi-art model: scores + logs beside the rules, never
	// decides. ART_MODEL_SHADOW_ENABLED=false disables instantly.
	ArtModelShadowEnabled  bool
	ArtModelShadowLogPath  string
	ArtModelShadowMaxBytes int

	// f20 api server (phase 1.5): listener default off (empty =
	// no listener, prod behavior unchanged). auth reuses the
	// hardchats passcode family; machine token is separate.
	APIListenAddr    string // BOWNSER_API_LISTEN, e.g. 127.0.0.1:8015
	APIPasscodeHash  string // BOUNCER_UI_PASSCODE_HASH
	APISessionSecret string // BOUNCER_UI_SECRET
	APIMachineToken  string // BOWNSER_API_TOKEN
	// APIMCPToken is the dedicated casu-mcp bouncer token
	// (BOWNSER_MCP_TOKEN, twin of casu-mcp's BOUNCER_MCP_TOKEN):
	// acts as the primary user, revocable without touching the
	// passcode session, machine token, or per-user tokens.
	// dec 16 2026 vercel-exit: casu-mcp bouncer module moved off
	// hardchats /api/bouncer/* onto this api.
	APIMCPToken   string // BOWNSER_MCP_TOKEN
	APITrustProxy bool   // BOWNSER_API_TRUST_PROXY
	// passkey login (dec 17 2026): credential registry beside the
	// users file by default (PasskeyRegistryPath); "off" disables
	// passkey login, passcode unaffected. rp id defaults to the
	// apex casuconsulto.click in apiserver (oz dec 20 2026, one
	// credential everywhere; legacy hardchats-rp credentials keep
	// verifying until an apex one exists); env overrides are for
	// dev only (changing rp id orphans enrolled keys).
	PasskeyFile   string // BOWNSER_PASSKEY_FILE
	PasskeyRPID   string // BOWNSER_PASSKEY_RP_ID
	PasskeyOrigin string // BOWNSER_PASSKEY_ORIGIN

	// kv transport kill switches (dec 16 2026 vercel-exit).
	// zero value = enabled (legacy parity, tests build Config{}
	// directly); "off"/"false"/"0"/"no"
	// disables. outbox off = daemon stops long-polling
	// /api/bouncer/outbox; kv-transport sends then queue in
	// the relay store until
	// re-enabled + restart (one-step rollback). ingest off =
	// no /ingest posts incl heartbeat (push fan-out rides
	// ingest today, so ingest stays on until push has a
	// daemon-side home).
	KVOutboxDisabled bool // BOWNSER_KV_OUTBOX=off
	KVIngestDisabled bool // BOWNSER_KV_INGEST=off

	// f34 typing autocomplete. per-user opt-in (default off,
	// persisted daemon-side) is the real gate; BOWNSER_COMPLETE=off
	// is the env kill switch. model leg: 343-harness explicit
	// local model, never autopick, never cloud. default harness
	// url is the ip-locked cloud caddy leg reachable from the ec2
	// api host (relay/harness.js topology); point it at
	// http://127.0.0.1:8085 if the harness ever moves on-host.
	// CompleteDir empty = <LogDir>/complete-corpus; "off" =
	// in-memory corpus only, nothing persisted.
	CompleteDisabled   bool   // BOWNSER_COMPLETE=off
	CompleteHarnessURL string // BOWNSER_COMPLETE_HARNESS_URL
	CompleteModel      string // BOWNSER_COMPLETE_MODEL, default lfm2:latest
	CompleteDir        string // BOWNSER_COMPLETE_DIR
	CompleteTimeoutMS  int    // BOWNSER_COMPLETE_TIMEOUT_MS, default 800
	// slice 2 whole-reply mode: deliberate press, not typing, so
	// the model wait cap is seconds, not the ghost budget.
	CompleteReplyTimeoutMS int // BOWNSER_COMPLETE_REPLY_TIMEOUT_MS, default 6000

	// f22 persistent outbox journal. empty path = default
	// <LogDir>/outbox-journal.ndjson; "off" disables (f21
	// in-memory behavior, labeled in daemon log).
	// f23 archive proxy: history/search via the python archive
	// service. token name matches the service's own env
	// (ARCHIVE_TOKEN); empty = history/search 503, labeled.
	ArchiveBase  string // BOWNSER_ARCHIVE_BASE, default http://127.0.0.1:8014
	ArchiveToken string // ARCHIVE_TOKEN

	OutboxJournalPath string // BOWNSER_OUTBOX_PATH
	OutboxMaxPending  int    // BOWNSER_OUTBOX_MAX, default 5000

	// accounts: every account is an entry in the 0600 users
	// file (BOWNSER_USERS_FILE). legacy flat irc env keys
	// synthesize the PrimaryUser account only while it is
	// absent from the file (migration; see accounts.go). load
	// failure is recorded, not fatal.
	PrimaryUser  string // BOWNSER_PRIMARY_USER, default oz (legacy synthesis + legacy ids)
	DefaultUser  string // BOWNSER_DEFAULT_USER (legacy ids; default PrimaryUser)
	PasscodeUser string // BOWNSER_PASSCODE_USER (default first admin)
	MCPUser      string // BOWNSER_MCP_USER (default passcode user)
	UsersFile    string // BOWNSER_USERS_FILE
	Users        []UserConfig
	UsersLoadErr string
	// LegacyIRC records that flat IRC_* keys were present in
	// env/.env, so synthesis does not fire on defaults alone.
	LegacyIRC bool
	// holder/brain split: empty socket = embedded holder
	// (single process). buffer = inbound lines retained while
	// no brain is attached.
	HolderSocket string // BOWNSER_HOLDER_SOCKET
	HolderBuffer int    // BOWNSER_HOLDER_BUFFER, default 10000
	// envLookup resolves *_env secret references; set by
	// FromEnv to the same env-over-.env lookup.
	envLookup func(string) (string, bool)
	fromEnv   bool
	// f33 sent-ledger: dir default <LogDir>/sent-ledger,
	// "off" disables (logged loudly; sends still work).
	LedgerDir      string // BOWNSER_LEDGER_DIR
	LedgerMaxBytes int    // BOWNSER_LEDGER_MAX_BYTES, default 8MiB

	// state store (STATE-STORE.md): per-user typed documents
	// (layout first) as atomic json files. empty =
	// <LogDir>/state.
	StateDir string // BOWNSER_STATE_DIR

	ArchiveToDrive          bool
	ArchiveFlushIntervalSec int
	LogDir                  string
	DriveFolderID           string // empty = unset
	GoogleServiceAccountKey string // empty = unset
}

// ParseBool mirrors parse_bool: 1/true/yes/on, case-insensitive.
func ParseBool(value *string, def bool) bool {
	if value == nil {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(*value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ParseInt mirrors parse_int: bad or empty input yields default.
func ParseInt(value *string, def int) int {
	if value == nil || strings.TrimSpace(*value) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(*value))
	if err != nil {
		return def
	}
	return n
}

// ParseFloat mirrors parse_float.
func ParseFloat(value *string, def float64) float64 {
	if value == nil || strings.TrimSpace(*value) == "" {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(*value), 64)
	if err != nil {
		return def
	}
	return f
}

// LoadEnvFile mirrors load_env_file: KEY=val lines, # comments,
// matching surrounding quotes stripped. missing file = empty map.
func LoadEnvFile(path string) map[string]string {
	loaded := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return loaded
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if len(val) >= 2 &&
			((val[0] == '"' && val[len(val)-1] == '"') ||
				(val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		loaded[key] = val
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "[config] Warning: failed reading %s: %v\n", path, err)
	}
	return loaded
}

// parseOnOff: default-on switch; only explicit off/false/0/no
// disables (a typo must not silently kill a transport).
func parseOnOff(v *string) bool {
	if v == nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(*v)) {
	case "off", "false", "0", "no":
		return false
	}
	return true
}

// splitList parses a comma list env value; empty = nil.
func splitList(raw string) []string {
	var out []string
	for _, c := range strings.Split(raw, ",") {
		if c = strings.TrimSpace(c); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// FromEnv mirrors BouncerConfig.from_env. envPath "" means ".env".
// lookup is injectable for tests; nil means os.LookupEnv.
func FromEnv(envPath string, lookup func(string) (string, bool)) Config {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if envPath == "" {
		envPath = ".env"
	}
	fileEnv := LoadEnvFile(envPath)

	get := func(key string) *string {
		if v, ok := lookup(key); ok && v != "" {
			return &v
		}
		if v, ok := fileEnv[key]; ok && v != "" {
			return &v
		}
		return nil
	}
	getOr := func(key, def string) string {
		if v := get(key); v != nil {
			return *v
		}
		return def
	}

	rawChannels := getOr("IRC_CHANNELS", "#test")
	var channels []string
	for _, c := range strings.Split(rawChannels, ",") {
		if c = strings.TrimSpace(c); c != "" {
			channels = append(channels, c)
		}
	}
	if len(channels) == 0 {
		channels = []string{"#test"}
	}

	usersFile := getOr("BOWNSER_USERS_FILE", "")
	var users []UserConfig
	usersLoadErr := ""
	if usersFile != "" {
		loaded, err := LoadUsersFile(usersFile)
		if err != nil {
			usersLoadErr = err.Error()
		} else {
			users = loaded
		}
	}

	port := ParseInt(get("IRC_PORT"), 6697)
	tls := ParseBool(get("IRC_TLS"), port == 6697)
	nick := getOr("IRC_NICK", "bouncer_bot")
	user := getOr("IRC_USER", nick)

	legacyIRC := false
	for _, k := range []string{"IRC_SERVER", "IRC_NICK", "IRC_CHANNELS", "IRC_SASL_USER"} {
		if get(k) != nil {
			legacyIRC = true
		}
	}
	return Config{
		LegacyIRC: legacyIRC,
		fromEnv:   true,
		envLookup: func(k string) (string, bool) {
			v := get(k)
			if v == nil {
				return "", false
			}
			return *v, true
		},
		IRCServer:   getOr("IRC_SERVER", "irc.libera.chat"),
		IRCPort:     port,
		IRCTLS:      tls,
		IRCNick:     nick,
		IRCUser:     user,
		IRCRealname: getOr("IRC_REALNAME", "IRC Bouncer Daemon"),
		IRCSASLUser: getOr("IRC_SASL_USER", ""),
		IRCSASLPass: getOr("IRC_SASL_PASS", ""),
		IRCChannels: channels,

		BouncerAPIBase: strings.TrimRight(
			getOr("BOUNCER_API_BASE", "https://hardchats.casuconsulto.click/api/bouncer"), "/"),
		BouncerAPIToken: getOr("BOUNCER_API_TOKEN", ""),
		AIShimChannels:  splitList(getOr("BOWNSER_AI_SHIM_CHANNELS", "")),

		IngestFlushMS:       ParseInt(get("INGEST_FLUSH_MS"), 300),
		OutboxPollMS:        ParseInt(get("OUTBOX_POLL_MS"), 300),
		MaxHistoryPerChan:   ParseInt(get("MAX_HISTORY_PER_CHAN"), 500),
		MaxIngestBufferSize: ParseInt(get("MAX_INGEST_BUFFER_SIZE"), 5000),
		IRCSendDelayMS:      ParseInt(get("IRC_SEND_DELAY_MS"), 700),

		BurstDetectionEnabled: ParseBool(get("BURST_DETECTION_ENABLED"), true),
		BurstWindowSec:        ParseFloat(get("BURST_WINDOW_SEC"), 1.5),
		BurstMaxSize:          ParseInt(get("BURST_MAX_SIZE"), 100),

		ArtModelShadowEnabled:  ParseBool(get("ART_MODEL_SHADOW_ENABLED"), true),
		ArtModelShadowLogPath:  getOr("ART_MODEL_SHADOW_LOG_PATH", "logs/art-model-shadow.ndjson"),
		ArtModelShadowMaxBytes: ParseInt(get("ART_MODEL_SHADOW_MAX_BYTES"), 10*1024*1024),

		APIListenAddr:    getOr("BOWNSER_API_LISTEN", ""),
		APIPasscodeHash:  getOr("BOUNCER_UI_PASSCODE_HASH", ""),
		APISessionSecret: getOr("BOUNCER_UI_SECRET", ""),
		APIMachineToken:  getOr("BOWNSER_API_TOKEN", ""),
		APIMCPToken:      getOr("BOWNSER_MCP_TOKEN", ""),
		APITrustProxy:    ParseBool(get("BOWNSER_API_TRUST_PROXY"), false),
		PasskeyFile:      getOr("BOWNSER_PASSKEY_FILE", ""),
		PasskeyRPID:      getOr("BOWNSER_PASSKEY_RP_ID", ""),
		PasskeyOrigin:    getOr("BOWNSER_PASSKEY_ORIGIN", ""),
		KVOutboxDisabled: !parseOnOff(get("BOWNSER_KV_OUTBOX")),
		KVIngestDisabled: !parseOnOff(get("BOWNSER_KV_INGEST")),

		CompleteDisabled: !parseOnOff(get("BOWNSER_COMPLETE")),
		CompleteHarnessURL: strings.TrimRight(
			getOr("BOWNSER_COMPLETE_HARNESS_URL", "https://cloud.casuconsulto.click/harness"), "/"),
		CompleteModel:          getOr("BOWNSER_COMPLETE_MODEL", "lfm2:latest"),
		CompleteDir:            getOr("BOWNSER_COMPLETE_DIR", ""),
		CompleteTimeoutMS:      ParseInt(get("BOWNSER_COMPLETE_TIMEOUT_MS"), 800),
		CompleteReplyTimeoutMS: ParseInt(get("BOWNSER_COMPLETE_REPLY_TIMEOUT_MS"), 6000),

		ArchiveBase: strings.TrimRight(
			getOr("BOWNSER_ARCHIVE_BASE", "http://127.0.0.1:8014"), "/"),
		ArchiveToken: getOr("ARCHIVE_TOKEN", ""),

		OutboxJournalPath: getOr("BOWNSER_OUTBOX_PATH", ""),
		OutboxMaxPending:  ParseInt(get("BOWNSER_OUTBOX_MAX"), 5000),

		PrimaryUser:    getOr("BOWNSER_PRIMARY_USER", "oz"),
		DefaultUser:    getOr("BOWNSER_DEFAULT_USER", ""),
		PasscodeUser:   getOr("BOWNSER_PASSCODE_USER", ""),
		MCPUser:        getOr("BOWNSER_MCP_USER", ""),
		HolderSocket:   getOr("BOWNSER_HOLDER_SOCKET", ""),
		HolderBuffer:   ParseInt(get("BOWNSER_HOLDER_BUFFER"), 10000),
		UsersFile:      usersFile,
		Users:          users,
		UsersLoadErr:   usersLoadErr,
		LedgerDir:      getOr("BOWNSER_LEDGER_DIR", ""),
		StateDir:       getOr("BOWNSER_STATE_DIR", ""),
		LedgerMaxBytes: ParseInt(get("BOWNSER_LEDGER_MAX_BYTES"), 8<<20),

		ArchiveToDrive:          ParseBool(get("ARCHIVE_TO_DRIVE"), false),
		ArchiveFlushIntervalSec: ParseInt(get("ARCHIVE_FLUSH_INTERVAL_SEC"), 3600),
		LogDir:                  getOr("LOG_DIR", "logs"),
		DriveFolderID:           getOr("DRIVE_FOLDER_ID", ""),
		GoogleServiceAccountKey: getOr("GOOGLE_SERVICE_ACCOUNT_KEY", ""),
	}
}

// StateStoreDir is the state-store root: BOWNSER_STATE_DIR, else
// <LogDir>/state (documents at state/<user>/layout.json).
func (c Config) StateStoreDir() string {
	if c.StateDir != "" {
		return c.StateDir
	}
	logDir := c.LogDir
	if logDir == "" {
		logDir = "logs"
	}
	return filepath.Join(logDir, "state")
}

// PasskeyRegistryPath is where enrolled passkey public keys live:
// BOWNSER_PASSKEY_FILE, else passkeys.json beside the users file
// (account state), else <LogDir>/passkeys.json. "off" = passkey
// login disabled (endpoints 503, passcode unaffected).
func (c Config) PasskeyRegistryPath() string {
	if c.PasskeyFile == "off" {
		return ""
	}
	if c.PasskeyFile != "" {
		return c.PasskeyFile
	}
	if c.UsersFile != "" {
		return filepath.Join(filepath.Dir(c.UsersFile), "passkeys.json")
	}
	logDir := c.LogDir
	if logDir == "" {
		logDir = "logs"
	}
	return filepath.Join(logDir, "passkeys.json")
}
