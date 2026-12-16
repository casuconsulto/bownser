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
	APITrustProxy    bool   // BOWNSER_API_TRUST_PROXY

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

	// f27 multi-user: primary user (legacy env config = this
	// user, migrated not duplicated) + additional users from a
	// 0600 json file (BOWNSER_USERS_FILE). load failure is
	// recorded, not fatal: oz's legacy connection is the job.
	PrimaryUser  string // BOWNSER_PRIMARY_USER, default oz
	UsersFile    string // BOWNSER_USERS_FILE
	Users        []UserConfig
	UsersLoadErr string
	// f33 sent-ledger: dir default <LogDir>/sent-ledger,
	// "off" disables (logged loudly; sends still work).
	LedgerDir      string // BOWNSER_LEDGER_DIR
	LedgerMaxBytes int    // BOWNSER_LEDGER_MAX_BYTES, default 8MiB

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

	return Config{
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
		APITrustProxy:    ParseBool(get("BOWNSER_API_TRUST_PROXY"), false),

		ArchiveBase: strings.TrimRight(
			getOr("BOWNSER_ARCHIVE_BASE", "http://127.0.0.1:8014"), "/"),
		ArchiveToken: getOr("ARCHIVE_TOKEN", ""),

		OutboxJournalPath: getOr("BOWNSER_OUTBOX_PATH", ""),
		OutboxMaxPending:  ParseInt(get("BOWNSER_OUTBOX_MAX"), 5000),

		PrimaryUser:    getOr("BOWNSER_PRIMARY_USER", "oz"),
		UsersFile:      usersFile,
		Users:          users,
		UsersLoadErr:   usersLoadErr,
		LedgerDir:      getOr("BOWNSER_LEDGER_DIR", ""),
		LedgerMaxBytes: ParseInt(get("BOWNSER_LEDGER_MAX_BYTES"), 8<<20),

		ArchiveToDrive:          ParseBool(get("ARCHIVE_TO_DRIVE"), false),
		ArchiveFlushIntervalSec: ParseInt(get("ARCHIVE_FLUSH_INTERVAL_SEC"), 3600),
		LogDir:                  getOr("LOG_DIR", "logs"),
		DriveFolderID:           getOr("DRIVE_FOLDER_ID", ""),
		GoogleServiceAccountKey: getOr("GOOGLE_SERVICE_ACCOUNT_KEY", ""),
	}
}
