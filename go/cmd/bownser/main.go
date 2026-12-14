// bownser in go: faithful port of the python irc bouncer daemon,
// then messenger, then other chat interfaces. see go/SPEC.md.
//
// the full pipeline runs including /ai (f8, step 4), but `run`
// is dev-guarded until the step 5 shadow run + cutover. plain
// `run` refuses; `run --dev` refuses a production api base
// unless --allow-prod-api is also given. safe default, labeled:
// nobody accidentally ingests/acks against the live hardchats
// api or submits real bidipoqo jobs from a stray dev run
// against prod config.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/ozmos343/bownser/go/internal/config"
	"github.com/ozmos343/bownser/go/internal/daemon"
)

// version is stamped at build time via -ldflags -X main.version=...
var version = "dev"

var prodAPIHosts = map[string]bool{
	"hardchats.casuconsulto.click": true,
	"casuconsulto.click":           true,
}

// checkRunGuard is the step-3 safe default described above.
func checkRunGuard(dev, allowProd bool, apiBase string) error {
	if !dev {
		return fmt.Errorf("go daemon is not cut over yet (spec step 5); " +
			"use `run --dev` for a dev/shadow run")
	}
	if allowProd {
		return nil
	}
	parsed, err := url.Parse(apiBase)
	if err == nil && prodAPIHosts[parsed.Hostname()] {
		return fmt.Errorf("api base %s is production; refusing without --allow-prod-api", apiBase)
	}
	return nil
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"run"}
	}
	switch args[0] {
	case "version", "--version", "-version":
		fmt.Println("bownser", version)
	case "run":
		if err := runDaemon(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "bownser:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "bownser: unknown subcommand %q (want run|version)\n", args[0])
		os.Exit(2)
	}
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	dev := fs.Bool("dev", false, "dev/shadow run (required until cutover)")
	allowProd := fs.Bool("allow-prod-api", false, "allow production api base in dev run")
	envFile := fs.String("env-file", envOr("ENV_FILE", ".env"), "path to .env configuration file")
	fs.StringVar(envFile, "e", *envFile, "path to .env configuration file")
	server := fs.String("server", "", "IRC server host (overrides IRC_SERVER)")
	fs.StringVar(server, "s", "", "IRC server host (overrides IRC_SERVER)")
	port := fs.Int("port", 0, "IRC server port (overrides IRC_PORT)")
	fs.IntVar(port, "p", 0, "IRC server port (overrides IRC_PORT)")
	nick := fs.String("nick", "", "IRC nickname (overrides IRC_NICK)")
	fs.StringVar(nick, "n", "", "IRC nickname (overrides IRC_NICK)")
	channels := fs.String("channels", "", "comma-separated channels (overrides IRC_CHANNELS)")
	fs.StringVar(channels, "c", "", "comma-separated channels (overrides IRC_CHANNELS)")
	apiBase := fs.String("api-base", "", "base URL for api (overrides BOUNCER_API_BASE)")
	// accepted for python main.py parity; log verbosity shaping is
	// f11 operability, not yet ported
	fs.Bool("verbose", false, "verbose debug logging")
	fs.Bool("v", false, "verbose debug logging")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := config.FromEnv(*envFile, nil)
	if *server != "" {
		cfg.IRCServer = *server
	}
	if *port != 0 {
		cfg.IRCPort = *port
	}
	if *nick != "" {
		cfg.IRCNick = *nick
	}
	if *channels != "" {
		cfg.IRCChannels = nil
		for _, c := range strings.Split(*channels, ",") {
			if c = strings.TrimSpace(c); c != "" {
				cfg.IRCChannels = append(cfg.IRCChannels, c)
			}
		}
	}
	if *apiBase != "" {
		cfg.BouncerAPIBase = strings.TrimRight(*apiBase, "/")
	}

	if err := checkRunGuard(*dev, *allowProd, cfg.BouncerAPIBase); err != nil {
		return err
	}

	log.SetFlags(log.LstdFlags)
	log.Printf("Initializing irc-bouncer (go, dev run)...")
	log.Printf("IRC Server: %s:%d (TLS=%v)", cfg.IRCServer, cfg.IRCPort, cfg.IRCTLS)
	log.Printf("Nick: %s | Channels: %v", cfg.IRCNick, cfg.IRCChannels)
	log.Printf("API Base: %s", cfg.BouncerAPIBase)

	d := daemon.New(daemon.Options{Config: cfg})
	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	d.Start()
	<-ctx.Done()
	log.Printf("Shutdown signal received.")
	d.Stop()
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
