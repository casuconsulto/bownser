// f11 run guard, retired deliberately: plain `run` is the
// production path (systemd calls it, no tty). the remaining
// safety: an interactive terminal + production api host refuses
// without --allow-prod-api, so a stray dev-checkout run against
// prod config still can't ingest/ack live by accident.
package main

import (
	"os"
	"testing"
)

// regression, first cutover attempt dec 13: systemd stdin is
// /dev/null, a character device — ModeCharDevice said "terminal"
// and the guard restart-looped the production unit. tcgets must
// say no for /dev/null and pipes.
func TestIsTerminal(t *testing.T) {
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if isTerminal(devNull) {
		t.Error("/dev/null reported as terminal")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if isTerminal(r) {
		t.Error("pipe reported as terminal")
	}
}

func TestRunGuard(t *testing.T) {
	prod := "https://hardchats.casuconsulto.click/api/bouncer"
	dev := "http://127.0.0.1:9999/api/bouncer"
	cases := []struct {
		name        string
		allowProd   bool
		interactive bool
		apiBase     string
		wantErr     bool
	}{
		{"plain run systemd prod ok", false, false, prod, false},
		{"plain run systemd dev ok", false, false, dev, false},
		{"interactive prod refused", false, true, prod, true},
		{"interactive prod explicit ok", true, true, prod, false},
		{"interactive dev ok", false, true, dev, false},
		{"interactive hub prod refused", false, true, "https://casuconsulto.click/api/bouncer", true},
	}
	for _, tc := range cases {
		err := checkRunGuard(tc.allowProd, tc.interactive, tc.apiBase)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", tc.name, err, tc.wantErr)
		}
	}
}
