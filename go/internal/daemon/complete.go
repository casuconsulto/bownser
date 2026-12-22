package daemon

// f34 wiring: corpus sources per account (archive namespaces +
// sent-ledger), refresh at startup + hourly, on-send append via
// the f33 ack seam (handleSentLedger). corpus + prefs live under
// <LogDir>/complete-corpus 0600 outside git; counts log, contents
// never do.

import (
	"context"
	"path/filepath"
	"time"

	"github.com/casuconsulto/bownser/go/internal/complete"
	"github.com/casuconsulto/bownser/go/internal/config"
)

func (d *Daemon) openComplete(cfg config.Config, accounts []config.UserConfig) {
	daemonLogDir := d.daemonLogDir
	ledgerDir := cfg.LedgerDir
	if ledgerDir == "" && daemonLogDir != "" {
		ledgerDir = filepath.Join(daemonLogDir, "sent-ledger")
	}
	sources := map[string]complete.UserSources{}
	for _, acct := range accounts {
		src := complete.UserSources{}
		if ledgerDir != "" && ledgerDir != "off" {
			src.LedgerPath = filepath.Join(ledgerDir, acct.Name+".ndjson")
		}
		for _, srv := range acct.Servers {
			logDir := srv.LogDir
			if logDir == "" {
				if daemonLogDir == "" {
					continue
				}
				logDir = filepath.Join(daemonLogDir, "users", acct.Name, srv.Name)
			}
			src.Archives = append(src.Archives,
				complete.ArchiveSource{Dir: logDir, Nick: srv.Nick})
		}
		sources[acct.Name] = src
	}
	dir := cfg.CompleteDir
	switch {
	case dir == "off":
		dir = ""
	case dir == "" && daemonLogDir != "":
		dir = filepath.Join(daemonLogDir, "complete-corpus")
	case dir == "":
		dir = "" // zero-value config (tests): in-memory only
	}
	svc, err := complete.NewService(complete.Options{
		Dir: dir,
		Model: &complete.HarnessModel{
			BaseURL:   cfg.CompleteHarnessURL,
			ModelName: cfg.CompleteModel,
		},
		KillSwitch:   cfg.CompleteDisabled,
		Timeout:      time.Duration(cfg.CompleteTimeoutMS) * time.Millisecond,
		ReplyTimeout: time.Duration(cfg.CompleteReplyTimeoutMS) * time.Millisecond,
		Sources:      sources,
		Logf:         d.logf,
	})
	if err != nil {
		d.logf("complete: open failed: %v; autocomplete unavailable", err)
		return
	}
	d.completeSvc = svc
	if cfg.CompleteDisabled {
		d.logf("complete: disabled by BOWNSER_COMPLETE=off")
	}
}

// completeLoop: startup corpus build (async — archive scan must
// not delay irc connect) + hourly refresh.
func (d *Daemon) completeLoop(ctx context.Context) {
	if d.completeSvc == nil {
		return
	}
	d.completeSvc.RefreshAll()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.completeSvc.RefreshAll()
		}
	}
}
