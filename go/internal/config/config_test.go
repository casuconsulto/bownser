// translated from go/tests/spec/bouncer-port.ptest f1, mirroring
// tests/test_config.py plus box-source defaults (go/INVENTORY.md).
package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func ptr(s string) *string { return &s }

func lookupFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestParseHelpers(t *testing.T) {
	for _, c := range []struct {
		in   *string
		def  bool
		want bool
	}{
		{ptr("true"), false, true},
		{ptr("1"), false, true},
		{ptr("YES"), false, true},
		{ptr("on"), false, true},
		{ptr("false"), true, false},
		{ptr("0"), true, false},
		{nil, false, false},
		{nil, true, true},
	} {
		if got := ParseBool(c.in, c.def); got != c.want {
			t.Errorf("ParseBool(%v,%v)=%v want %v", c.in, c.def, got, c.want)
		}
	}
	for _, c := range []struct {
		in   *string
		want int
	}{
		{ptr("123"), 123},
		{ptr("invalid"), 10},
		{ptr(""), 10},
		{nil, 10},
	} {
		if got := ParseInt(c.in, 10); got != c.want {
			t.Errorf("ParseInt(%v)=%d want %d", c.in, got, c.want)
		}
	}
	if got := ParseFloat(ptr("2.5"), 1.5); got != 2.5 {
		t.Errorf("ParseFloat=%v want 2.5", got)
	}
	if got := ParseFloat(ptr("junk"), 1.5); got != 1.5 {
		t.Errorf("ParseFloat junk=%v want 1.5", got)
	}
}

func TestLoadEnvFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := "\n# comment\nIRC_SERVER=chat.freenode.net\nIRC_PORT=6667\n" +
		"IRC_TLS=false\nIRC_CHANNELS=\"#chan1, #chan2\"\n" +
		"QUOTED_VAL=\"some value\"\nSINGLE_QUOTED='another value'\nNOEQUALS\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	data := LoadEnvFile(path)
	for k, want := range map[string]string{
		"IRC_SERVER": "chat.freenode.net", "IRC_PORT": "6667",
		"IRC_TLS": "false", "QUOTED_VAL": "some value",
		"SINGLE_QUOTED": "another value",
	} {
		if data[k] != want {
			t.Errorf("%s=%q want %q", k, data[k], want)
		}
	}
	if got := LoadEnvFile(filepath.Join(t.TempDir(), "missing")); len(got) != 0 {
		t.Errorf("missing file: got %v want empty", got)
	}
}

// f1: defaults are the box defaults, every key.
func TestDefaults(t *testing.T) {
	cfg := FromEnv(filepath.Join(t.TempDir(), "missing"), lookupFrom(nil))
	cfg.envLookup = nil // func field; resolution covered in accounts tests
	cfg.fromEnv = false
	want := Config{
		IRCServer: "irc.libera.chat", IRCPort: 6697, IRCTLS: true,
		IRCNick: "bouncer_bot", IRCUser: "bouncer_bot",
		IRCRealname: "IRC Bouncer Daemon", IRCChannels: []string{"#test"},
		BouncerAPIBase: "https://hardchats.casuconsulto.click/api/bouncer",
		IngestFlushMS:  300, OutboxPollMS: 300, MaxHistoryPerChan: 500,
		MaxIngestBufferSize: 5000, IRCSendDelayMS: 700,
		BurstDetectionEnabled: true, BurstWindowSec: 1.5, BurstMaxSize: 100,
		ArtModelShadowEnabled:   true,
		ArtModelShadowLogPath:   "logs/art-model-shadow.ndjson",
		ArtModelShadowMaxBytes:  10 * 1024 * 1024,
		OutboxMaxPending:        5000,                                       // f22
		ArchiveBase:             "http://127.0.0.1:8014",                    // f23
		PrimaryUser:             "oz",                                       // f27
		LedgerMaxBytes:          8 << 20,                                    // f33
		CompleteHarnessURL:      "https://cloud.casuconsulto.click/harness", // f34
		CompleteModel:           "lfm2:latest",                              // f34
		CompleteTimeoutMS:       800,                                        // f34
		CompleteReplyTimeoutMS:  6000,                                       // f34 slice 2
		HolderBuffer:            10000,
		ArchiveFlushIntervalSec: 3600, LogDir: "logs",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("defaults mismatch\n got %+v\nwant %+v", cfg, want)
	}
}

// f1: env overrides, .env overlay, empty-counts-as-unset, tls
// default follows port, user defaults to nick, slash stripping.
func TestFromEnvOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(
		"IRC_SERVER=file.example\nIRC_NICK=filenick\nLOG_DIR=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := FromEnv(path, lookupFrom(map[string]string{
		"IRC_SERVER": "irc.custom.org", "IRC_PORT": "7000",
		"IRC_CHANNELS": "#dev,#ops", "BOUNCER_API_BASE": "https://custom.api/v1/",
		"IRC_SEND_DELAY_MS": "500", "IRC_TLS": "",
	}))
	if cfg.IRCServer != "irc.custom.org" || cfg.IRCPort != 7000 ||
		cfg.IRCSendDelayMS != 500 {
		t.Errorf("override mismatch: %+v", cfg)
	}
	if !reflect.DeepEqual(cfg.IRCChannels, []string{"#dev", "#ops"}) {
		t.Errorf("channels %v", cfg.IRCChannels)
	}
	if cfg.BouncerAPIBase != "https://custom.api/v1" {
		t.Errorf("api base %q", cfg.BouncerAPIBase)
	}
	if cfg.IRCNick != "filenick" || cfg.IRCUser != "filenick" {
		t.Errorf("nick/user %q/%q want filenick/filenick", cfg.IRCNick, cfg.IRCUser)
	}
	if cfg.IRCTLS {
		t.Errorf("tls should default false on port 7000")
	}
	if cfg.LogDir != "logs" {
		t.Errorf("empty LOG_DIR in .env should count unset, got %q", cfg.LogDir)
	}
}

// f1: never a config that ran python fails in go — junk values
// fall back, empty channels reset, nothing errors.
func TestJunkFallsBack(t *testing.T) {
	cfg := FromEnv(filepath.Join(t.TempDir(), "missing"), lookupFrom(map[string]string{
		"IRC_PORT": "notaport", "IRC_CHANNELS": " , ,",
		"BURST_WINDOW_SEC": "soon", "INGEST_FLUSH_MS": "-5",
	}))
	if cfg.IRCPort != 6697 || !cfg.IRCTLS {
		t.Errorf("port/tls %d/%v want 6697/true", cfg.IRCPort, cfg.IRCTLS)
	}
	if !reflect.DeepEqual(cfg.IRCChannels, []string{"#test"}) {
		t.Errorf("channels %v want [#test]", cfg.IRCChannels)
	}
	if cfg.BurstWindowSec != 1.5 {
		t.Errorf("burst window %v want 1.5", cfg.BurstWindowSec)
	}
	if cfg.IngestFlushMS != -5 {
		t.Errorf("python accepts -5 verbatim, got %d", cfg.IngestFlushMS)
	}
}

// f23: archive proxy config (history/search via archive service).
func TestArchiveProxyConfig(t *testing.T) {
	empty := func(string) (string, bool) { return "", false }
	cfg := FromEnv("/nonexistent/.env", empty)
	if cfg.ArchiveBase != "http://127.0.0.1:8014" || cfg.ArchiveToken != "" {
		t.Fatalf("archive defaults base=%q token set=%v", cfg.ArchiveBase, cfg.ArchiveToken != "")
	}
	env := map[string]string{
		"BOWNSER_ARCHIVE_BASE": "http://127.0.0.1:9999/",
		"ARCHIVE_TOKEN":        "tok",
	}
	cfg = FromEnv("/nonexistent/.env", func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if cfg.ArchiveBase != "http://127.0.0.1:9999" || cfg.ArchiveToken != "tok" {
		t.Fatalf("archive env base=%q token=%q", cfg.ArchiveBase, cfg.ArchiveToken)
	}
}

// dec 16 2026 vercel-exit: kv kill switches default on, explicit
// off disables, junk stays on; mcp token reads from env.
func TestKVKillSwitchesAndMCPToken(t *testing.T) {
	empty := func(string) (string, bool) { return "", false }
	cfg := FromEnv("/nonexistent/.env", empty)
	if cfg.KVOutboxDisabled || cfg.KVIngestDisabled {
		t.Fatalf("kv defaults must be enabled: %+v", cfg)
	}
	env := map[string]string{
		"BOWNSER_KV_OUTBOX": "off",
		"BOWNSER_KV_INGEST": "junk",
		"BOWNSER_MCP_TOKEN": "mcp-tok",
	}
	cfg = FromEnv("/nonexistent/.env", func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if !cfg.KVOutboxDisabled {
		t.Errorf("BOWNSER_KV_OUTBOX=off must disable outbox polling")
	}
	if cfg.KVIngestDisabled {
		t.Errorf("junk BOWNSER_KV_INGEST must stay enabled")
	}
	if cfg.APIMCPToken != "mcp-tok" {
		t.Errorf("mcp token not read from env")
	}
}

func TestCompleteConfig(t *testing.T) {
	empty := func(string) (string, bool) { return "", false }
	cfg := FromEnv("/nonexistent/.env", empty)
	if cfg.CompleteDisabled {
		t.Errorf("complete must default enabled (per-user opt-in is the gate)")
	}
	if cfg.CompleteModel != "lfm2:latest" {
		t.Errorf("default model = %q, want explicit lfm2:latest", cfg.CompleteModel)
	}
	if cfg.CompleteHarnessURL != "https://cloud.casuconsulto.click/harness" {
		t.Errorf("default harness url = %q", cfg.CompleteHarnessURL)
	}
	if cfg.CompleteReplyTimeoutMS != 6000 {
		t.Errorf("default reply timeout = %d, want 6000 (whole reply, deliberate press)", cfg.CompleteReplyTimeoutMS)
	}
	env := map[string]string{
		"BOWNSER_COMPLETE":                  "off",
		"BOWNSER_COMPLETE_MODEL":            "lfm2:latest",
		"BOWNSER_COMPLETE_HARNESS_URL":      "http://127.0.0.1:8085/",
		"BOWNSER_COMPLETE_DIR":              "/tmp/corpus",
		"BOWNSER_COMPLETE_TIMEOUT_MS":       "600",
		"BOWNSER_COMPLETE_REPLY_TIMEOUT_MS": "4500",
	}
	cfg = FromEnv("/nonexistent/.env", func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if !cfg.CompleteDisabled {
		t.Errorf("BOWNSER_COMPLETE=off must kill the feature")
	}
	if cfg.CompleteHarnessURL != "http://127.0.0.1:8085" {
		t.Errorf("harness url trailing slash not trimmed: %q", cfg.CompleteHarnessURL)
	}
	if cfg.CompleteDir != "/tmp/corpus" || cfg.CompleteTimeoutMS != 600 ||
		cfg.CompleteReplyTimeoutMS != 4500 {
		t.Errorf("complete dir/timeout not read: %+v", cfg)
	}
}
