// package irc is f2+f3: the irc connection and inbound events,
// ported faithfully from bouncer/irc.py. python live behavior wins
// over the ptest intake where they disagree.
package irc

import (
	"crypto/rand"
	"fmt"
	"time"
)

// Event mirrors bouncer.irc.IrcEvent. the json shape is to_dict():
// flat fields always, extra only when it carries something, raw
// never serialized. prefix is daemon-added (f4 enrichment): nil
// until stamped, so an empty-string prefix still serializes the
// way python's dict does.
type Event struct {
	ID      string         `json:"id"`
	TS      float64        `json:"ts"`
	Type    string         `json:"type"` // privmsg, notice, action, join, part, quit, nick, topic, mode, kick, names, names_end
	Channel string         `json:"channel"`
	Nick    string         `json:"nick"`
	Target  string         `json:"target"`
	Text    string         `json:"text"`
	Prefix  *string        `json:"prefix,omitempty"`
	Extra   map[string]any `json:"extra,omitempty"`

	// burst/art fields (f5), present only on art events, exactly as
	// python's summary/single-line dicts carry them. ArtIDs is
	// daemon-internal: the archive ndjson keeps it, ingest strips it.
	IsArt      bool     `json:"is_art,omitempty"`
	BurstCount int      `json:"burst_count,omitempty"`
	ArtLines   []string `json:"art_lines,omitempty"`
	ArtIDs     []string `json:"art_ids,omitempty"`
	ArtReason  string   `json:"art_reason,omitempty"`
	// Echo marks daemon-synthesized outbound echo events (f7).
	Echo bool `json:"echo,omitempty"`

	Raw string `json:"-"`
}

func newEventID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is effectively unreachable; fall back
		// to a time-derived id rather than dropping the event.
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4, as uuid.uuid4()
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func nowTS() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}
