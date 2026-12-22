// bownser in go: faithful port of the python irc bouncer daemon,
// then messenger, then other chat interfaces. see go/SPEC.md.
//
// f11: the dev run guard is retired deliberately. plain `run`
// is the production path; the systemd unit calls it. remaining
// safety, labeled: an interactive terminal (a dev checkout,
// never systemd) with a production api base refuses without
// --allow-prod-api, so a stray manual run against prod config
// still cannot ingest/ack live by accident. --dev remains accepted for shadow-run scripts and
// means the same interactive check applies.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"unsafe"

	"github.com/casuconsulto/bownser/go/internal/config"
	"github.com/casuconsulto/bownser/go/internal/daemon"
	"github.com/casuconsulto/bownser/go/internal/holder"
)

// version is stamped at build time via -ldflags -X main.version=...
var version = "dev"

var prodAPIHosts = map[string]bool{
	"hardchats.casuconsulto.click": true,
	"casuconsulto.click":           true,
}

// checkRunGuard: see package comment. interactive = stdin is a
// real terminal (tcgets ioctl succeeds); systemd services get
// /dev/null, which is a character device but not a tty — the
// first cutover attempt (dec 13) restart-looped on exactly that
// distinction, so do not "simplify" this back to ModeCharDevice.
func checkRunGuard(allowProd, interactive bool, apiBase string) error {
	if allowProd || !interactive {
		return nil
	}
	parsed, err := url.Parse(apiBase)
	if err == nil && prodAPIHosts[parsed.Hostname()] {
		return fmt.Errorf("api base %s is production and stdin is a terminal; "+
			"refusing without --allow-prod-api (systemd runs are unaffected)", apiBase)
	}
	return nil
}

func stdinIsTerminal() bool { return isTerminal(os.Stdin) }

// isTerminal: tcgets ioctl (linux). /dev/null, pipes, and files
// fail it; a real tty succeeds.
func isTerminal(f *os.File) bool {
	var termios [64]byte
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(),
		uintptr(0x5401), // TCGETS
		uintptr(unsafe.Pointer(&termios[0])))
	return errno == 0
}

// versionString: -ldflags stamp wins; else vcs revision from
// build info; else dev.
func versionString() string {
	v := version
	if v == "dev" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				if s.Key == "vcs.revision" && len(s.Value) >= 7 {
					v = s.Value[:7]
				}
			}
		}
	}
	return "bownser " + v
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"run"}
	}
	switch args[0] {
	case "version", "--version", "-version":
		fmt.Println(versionString())
	case "api":
		if err := runAPI(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "bownser:", err)
			os.Exit(1)
		}
	case "holder":
		if err := runHolder(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "bownser:", err)
			os.Exit(1)
		}
	case "run":
		if err := runDaemon(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "bownser:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "bownser: unknown subcommand %q (want run|holder|api|version)\n", args[0])
		os.Exit(2)
	}
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.Bool("dev", false, "dev/shadow run (accepted; interactive prod check still applies)")
	allowProd := fs.Bool("allow-prod-api", false, "allow production api base from a terminal")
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
	verbose := fs.Bool("verbose", false, "enable verbose debug logging")
	fs.BoolVar(verbose, "v", false, "enable verbose debug logging")
	logFile := fs.String("log-file", "logs/bouncer-daemon.log", "path to daemon log file")
	pidFile := fs.String("pid-file", "irc-bouncer.pid", "path to PID tracking file")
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

	if err := checkRunGuard(*allowProd, stdinIsTerminal(), cfg.BouncerAPIBase); err != nil {
		return err
	}

	closeLog, err := setupLogging(*verbose, *logFile, os.Stderr)
	if err != nil {
		return err
	}
	defer closeLog()

	// python main.py: alive pid -> warn + exit 0
	ok, pidErr := checkAndWritePid(*pidFile)
	if pidErr != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not write pid file %s: %v\n", *pidFile, pidErr)
	}
	if !ok {
		logInfof("Another instance of irc-bouncer is already running according to %s. Exiting.", *pidFile)
		os.Exit(0)
	}
	defer removePid(*pidFile)

	logInfof("Initializing irc-bouncer...")
	logDebugf("version %s verbose=%v log-file=%s pid-file=%s", versionString(), *verbose, *logFile, *pidFile)
	logInfof("IRC Server: %s:%d (TLS=%v)", cfg.IRCServer, cfg.IRCPort, cfg.IRCTLS)
	logInfof("Nick: %s | Channels: %v", cfg.IRCNick, cfg.IRCChannels)
	logInfof("API Base: %s", cfg.BouncerAPIBase)

	d := daemon.New(daemon.Options{Config: cfg, Version: versionString()})
	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	d.Start()
	<-ctx.Done()
	logInfof("Shutdown signal received.")
	d.Stop()
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// runHolder is the connection-holder process: owns irc
// sockets, serves the brain over BOWNSER_HOLDER_SOCKET.
// brain restarts do not drop irc presence.
func runHolder(args []string) error {
	fs := flag.NewFlagSet("holder", flag.ContinueOnError)
	envFile := fs.String("env-file", envOr("ENV_FILE", ".env"), "path to .env configuration file")
	fs.StringVar(envFile, "e", *envFile, "path to .env configuration file")
	socket := fs.String("socket", "", "holder unix socket (overrides BOWNSER_HOLDER_SOCKET)")
	logFile := fs.String("log-file", "logs/bouncer-holder.log", "path to holder log file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := config.FromEnv(*envFile, nil)
	if *socket != "" {
		cfg.HolderSocket = *socket
	}
	if cfg.HolderSocket == "" {
		return fmt.Errorf("BOWNSER_HOLDER_SOCKET not set")
	}
	closeLog, err := setupLogging(false, *logFile, os.Stderr)
	if err != nil {
		return err
	}
	defer closeLog()
	logInfof("bownser holder %s socket=%s accounts=%d", versionString(), cfg.HolderSocket, len(cfg.Accounts()))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	h := holder.New(cfg, versionString(), logInfof)
	return h.Serve(ctx, cfg.HolderSocket)
}
