// pending stubs mirroring go/tests/spec/bouncer-port.ptest.
// each later slice replaces its stub with translated tests, red
// first. they report in every run via t.Skip; no feature caseless.
package pending

import "testing"

func TestF2IRCConnection(t *testing.T) { t.Skip("pending: f2 irc connection (spec step 2)") }
func TestF3InboundEvents(t *testing.T) { t.Skip("pending: f3 inbound events (spec step 2)") }
func TestF4ChannelState(t *testing.T)  { t.Skip("pending: f4 channel state (spec step 2)") }
func TestF5BurstAnsi(t *testing.T)     { t.Skip("pending: f5 burst/ansi + shadow model (spec step 3)") }
func TestF6Ingest(t *testing.T)        { t.Skip("pending: f6 ingest pipeline (spec step 3)") }
func TestF7Outbox(t *testing.T)        { t.Skip("pending: f7 outbox/send queue (spec step 3)") }
func TestF8AICommand(t *testing.T) {
	t.Skip("pending: f8 /ai bidipoqo contract pinned in INVENTORY.md (spec step 4)")
}
func TestF9Archive(t *testing.T) {
	t.Skip("pending: f9 archive ndjson; f9b archive service port undecided (spec step 3)")
}
func TestF10Shutdown(t *testing.T)    { t.Skip("pending: f10 graceful shutdown (spec step 3)") }
func TestF11Operability(t *testing.T) { t.Skip("pending: f11 rss/version/logs (spec step 5)") }
func TestF12MessengerSpike(t *testing.T) {
	t.Skip("pending: f12 blocked on oz explicit go + cookies, scoped hold")
}
func TestF13MessengerBackend(t *testing.T) { t.Skip("pending: f13 after f12") }
func TestF14MessengerMedia(t *testing.T)   { t.Skip("pending: f14 after f13") }
func TestF15MessengerHealth(t *testing.T)  { t.Skip("pending: f15 after f13") }
func TestF16TUI(t *testing.T)              { t.Skip("pending: f16 phase 3") }
func TestF17MatrixBackend(t *testing.T)    { t.Skip("pending: f17 phase 3") }
func TestF18Homeserver(t *testing.T)       { t.Skip("pending: f18 separate spec, after f17") }
func TestF19WebOnCoreAPI(t *testing.T)     { t.Skip("pending: f19 after f16") }
