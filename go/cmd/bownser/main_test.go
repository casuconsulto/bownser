// run guard: plain `run` must never go live against production
// config by accident (step 3 safe default, labeled in main.go).
package main

import "testing"

func TestRunGuard(t *testing.T) {
	prod := "https://hardchats.casuconsulto.click/api/bouncer"
	dev := "http://127.0.0.1:9999/api/bouncer"
	cases := []struct {
		name      string
		devFlag   bool
		allowProd bool
		apiBase   string
		wantErr   bool
	}{
		{"plain run refused", false, false, dev, true},
		{"plain run prod refused", false, false, prod, true},
		{"dev local ok", true, false, dev, false},
		{"dev prod refused", true, false, prod, true},
		{"dev prod explicit ok", true, true, prod, false},
		{"dev hub prod refused", true, false, "https://casuconsulto.click/api/bouncer", true},
	}
	for _, tc := range cases {
		err := checkRunGuard(tc.devFlag, tc.allowProd, tc.apiBase)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", tc.name, err, tc.wantErr)
		}
	}
}
