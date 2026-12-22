package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiserver"
	"github.com/casuconsulto/bownser/go/internal/complete"
	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/statestore"
)

// `bownser api`: standalone f20 api server (dev/preview proof and
// a possible separate-unit shape). the daemon-embedded listener
// (BOWNSER_API_LISTEN) is the production shape; this serves the
// configured channels with no live irc state behind it, labeled
// connected=false. fails closed without auth material.
type staticState struct{ cfg config.Config }

func (s staticState) Status() apiserver.Status {
	return apiserver.Status{Nick: s.cfg.IRCNick, Server: s.cfg.IRCServer,
		Connected: false, Version: versionString()}
}

func (s staticState) Conversations() []apiserver.Conversation {
	var out []apiserver.Conversation
	for _, ch := range s.cfg.IRCChannels {
		out = append(out, apiserver.Conversation{
			ID:       "irc:" + s.defaultUser() + ":" + s.cfg.IRCServer + ":" + ch,
			Protocol: "irc", User: s.defaultUser(),
			Server: s.cfg.IRCServer, Channel: ch,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// f23: standalone api has no live membership; configured
// channels report found-empty, dms their peer row.
func (s staticState) Users(conversation string) ([]apiserver.User, bool) {
	channel, err := s.resolve(conversation)
	if err != nil {
		return nil, false
	}
	if !strings.HasPrefix(channel, "#") && !strings.HasPrefix(channel, "&") {
		return []apiserver.User{{Nick: channel}}, true
	}
	for _, ch := range s.cfg.IRCChannels {
		if ch == channel {
			return []apiserver.User{}, true
		}
	}
	return nil, false
}

func (s staticState) defaultUser() string {
	return s.cfg.DefaultAccountName()
}

func (s staticState) resolve(conversation string) (string, error) {
	// final shape + legacy alias
	prefix := "irc:" + s.defaultUser() + ":" + s.cfg.IRCServer + ":"
	if !strings.HasPrefix(conversation, prefix) {
		prefix = "irc:" + s.cfg.IRCServer + ":"
	}
	if !strings.HasPrefix(conversation, prefix) {
		return "", fmt.Errorf("unknown conversation %q", conversation)
	}
	channel := strings.TrimPrefix(conversation, prefix)
	if channel == "" || strings.ContainsAny(channel, " \r\n\x00") {
		return "", fmt.Errorf("bad channel in conversation id")
	}
	return channel, nil
}

func runAPI(args []string) error {
	fs := flag.NewFlagSet("api", flag.ContinueOnError)
	envFile := fs.String("env-file", envOr("ENV_FILE", ".env"), "path to .env configuration file")
	listen := fs.String("listen", "", "listen addr (overrides BOWNSER_API_LISTEN; default 127.0.0.1:8015)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := config.FromEnv(*envFile, nil)
	addr := *listen
	if addr == "" {
		addr = cfg.APIListenAddr
	}
	if addr == "" {
		addr = "127.0.0.1:8015"
	}
	// f34: standalone api serves /complete from the same corpus
	// sources the daemon would (dev/preview proof shape).
	sources := map[string]complete.UserSources{}
	for _, acct := range cfg.Accounts() {
		src := complete.UserSources{
			LedgerPath: filepath.Join(cfg.LogDir, "sent-ledger", acct.Name+".ndjson"),
		}
		for _, srvCfg := range acct.Servers {
			logDir := srvCfg.LogDir
			if logDir == "" {
				logDir = filepath.Join(cfg.LogDir, "users", acct.Name, srvCfg.Name)
			}
			src.Archives = append(src.Archives,
				complete.ArchiveSource{Dir: logDir, Nick: srvCfg.Nick})
		}
		sources[acct.Name] = src
	}
	completeDir := cfg.CompleteDir
	if completeDir == "" {
		completeDir = filepath.Join(cfg.LogDir, "complete-corpus")
	} else if completeDir == "off" {
		completeDir = ""
	}
	completeSvc, _ := complete.NewService(complete.Options{
		Dir: completeDir,
		Model: &complete.HarnessModel{
			BaseURL: cfg.CompleteHarnessURL, ModelName: cfg.CompleteModel,
		},
		KillSwitch:   cfg.CompleteDisabled,
		Timeout:      time.Duration(cfg.CompleteTimeoutMS) * time.Millisecond,
		ReplyTimeout: time.Duration(cfg.CompleteReplyTimeoutMS) * time.Millisecond,
		Sources:      sources,
	})
	if completeSvc != nil {
		go completeSvc.RefreshAll()
	}
	srv := apiserver.New(apiserver.Options{
		PasscodeHash:  cfg.APIPasscodeHash,
		Secret:        cfg.APISessionSecret,
		MachineToken:  cfg.APIMachineToken,
		TrustProxy:    cfg.APITrustProxy,
		State:         staticState{cfg},
		DefaultUser:   cfg.DefaultAccountName(),
		DefaultServer: cfg.IRCServer,
		AdminUsers:    []string{cfg.DefaultAccountName()},
		MCPUser:       cfg.MCPAccountName(),
		SessionUser:   cfg.PasscodeAccountName(),
		Archive:       apiserver.NewArchiveClient(cfg.ArchiveBase, cfg.ArchiveToken, staticState{cfg}.resolve),
		Complete:      completeSvc,
		StateStore:    statestore.New(cfg.StateStoreDir(), cfg.DefaultAccountName()),
		PasskeyFile:   cfg.PasskeyRegistryPath(),
		PasskeyRPID:   cfg.PasskeyRPID,
		PasskeyOrigin: cfg.PasskeyOrigin,
	})
	if !srv.Configured() {
		return fmt.Errorf("no auth material configured " +
			"(BOUNCER_UI_PASSCODE_HASH/BOUNCER_UI_SECRET/BOWNSER_API_TOKEN); " +
			"refusing to serve unauthenticated api")
	}
	fmt.Fprintf(os.Stderr, "bownser api listening on %s (auth required on every endpoint)\n", addr)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return srv.ListenAndServe(ctx, addr)
}
