// package channelstate is f4: per-channel membership state, ported
// faithfully from bouncer/channel_state.py, plus the dm-tagging and
// role-prefix stamping daemon.py applies to every inbound event.
//
// this is the daemon's single source of truth for the user list: fed
// every membership-changing event, nothing else mutates it, so the
// snapshot is always current state and the ui replaces wholesale.
//
// modes: q owner ~, a admin &, o op @, h halfop %, v voice +.
// stored as letters; prefix derives from the highest mode held.
// nicks keyed case-insensitively, display casing from the most
// recent event that named them.
package channelstate

import (
	"reflect"
	"sort"
	"strings"

	"github.com/casuconsulto/bownser/go/internal/irc"
)

var modePrefix = map[byte]string{'q': "~", 'a': "&", 'o': "@", 'h': "%", 'v': "+"}
var modeRank = map[byte]int{'q': 0, 'a': 1, 'o': 2, 'h': 3, 'v': 4}
var prefixMode = map[byte]byte{'~': 'q', '&': 'a', '@': 'o', '%': 'h', '+': 'v'}

// mode letters that take a parameter in a MODE line. only user
// modes mutate membership, but the rest still consume a parameter
// or the targets shift by one.
var paramModesAdd = map[byte]bool{
	'q': true, 'a': true, 'o': true, 'h': true, 'v': true,
	'b': true, 'e': true, 'I': true, 'k': true, 'l': true,
}
var paramModesDel = map[byte]bool{
	'q': true, 'a': true, 'o': true, 'h': true, 'v': true,
	'b': true, 'e': true, 'I': true,
}

func key(nick string) string { return strings.ToLower(nick) }

// modesStr is the canonical mode string, highest privilege first.
func modesStr(modes map[byte]bool) string {
	letters := make([]byte, 0, len(modes))
	for m := range modes {
		letters = append(letters, m)
	}
	sort.Slice(letters, func(i, j int) bool {
		ri, ok := modeRank[letters[i]]
		if !ok {
			ri = 99
		}
		rj, ok := modeRank[letters[j]]
		if !ok {
			rj = 99
		}
		return ri < rj
	})
	return string(letters)
}

func prefix(modes map[byte]bool) string {
	for _, letter := range []byte{'q', 'a', 'o', 'h', 'v'} {
		if modes[letter] {
			return modePrefix[letter]
		}
	}
	return ""
}

// ParseNamesEntry parses one NAMES entry such as '@+nick' into
// nick + mode letters. prefixes stack: '@+nick' is op+voice.
func ParseNamesEntry(entry string) (string, map[byte]bool) {
	modes := map[byte]bool{}
	i := 0
	for i < len(entry) {
		mode, ok := prefixMode[entry[i]]
		if !ok {
			break
		}
		modes[mode] = true
		i++
	}
	return entry[i:], modes
}

// ModeChange is one (adding, letter, target) from a MODE line;
// Target "" means the mode took no parameter (or none was left).
type ModeChange struct {
	Adding bool
	Letter byte
	Target string
}

// ParseModeLine parses '+oo-v nick1 nick2 nick3'. only
// parameter-taking modes consume a target.
func ParseModeLine(modeStr string) []ModeChange {
	parts := strings.Fields(modeStr)
	if len(parts) == 0 {
		return nil
	}
	changes, targets := parts[0], parts[1:]
	var out []ModeChange
	adding := true
	ti := 0
	for i := 0; i < len(changes); i++ {
		ch := changes[i]
		switch ch {
		case '+':
			adding = true
		case '-':
			adding = false
		default:
			paramModes := paramModesDel
			if adding {
				paramModes = paramModesAdd
			}
			target := ""
			if paramModes[ch] && ti < len(targets) {
				target = targets[ti]
				ti++
			}
			out = append(out, ModeChange{Adding: adding, Letter: ch, Target: target})
		}
	}
	return out
}

// User is one snapshot row, json shape identical to python's dicts.
type User struct {
	Nick   string `json:"nick"`
	Modes  string `json:"modes"`
	Prefix string `json:"prefix"`
}

type entry struct {
	nick  string
	modes map[byte]bool
}

// State is ChannelState: membership + modes for every channel.
type State struct {
	channels   map[string]map[string]*entry
	namesStage map[string]map[string]*entry
	// SelfNick: a kick naming it clears the channel. the daemon
	// keeps it synced with the client's nick (433 collisions).
	SelfNick string
	// channels cleared (reconnect, kick) and not yet rebuilt:
	// SnapshotAll reports them empty so the api overwrites the
	// old stored list instead of leaving a stale one current.
	cleared map[string]bool
	// f23: last topic per channel (332/topic events), for the
	// api conversation shape. kv users snapshot unchanged.
	topics map[string]string
}

func New(selfNick string) *State {
	return &State{
		channels:   map[string]map[string]*entry{},
		namesStage: map[string]map[string]*entry{},
		SelfNick:   selfNick,
		cleared:    map[string]bool{},
		topics:     map[string]string{},
	}
}

// Channels returns sorted channel names with live membership.
func (s *State) Channels() []string {
	out := make([]string, 0, len(s.channels))
	for ch := range s.channels {
		out = append(out, ch)
	}
	sort.Strings(out)
	return out
}

// ChannelsFor returns sorted channels a nick is currently a
// member of. quit/nick events carry no channel of their own;
// the daemon fans them out to these so each channel's log shows
// the departure/rename (dec 27 2026: quits stored channel-less
// never reached any channel view).
func (s *State) ChannelsFor(nick string) []string {
	out := []string{}
	for ch, users := range s.channels {
		if _, ok := users[key(nick)]; ok {
			out = append(out, ch)
		}
	}
	sort.Strings(out)
	return out
}

// PrefixFor is the role prefix a nick holds right now, or "".
// the daemon stamps it onto each message at receipt, so the stored
// row shows the role its author had when written.
func (s *State) PrefixFor(channel, nick string) string {
	users := s.channels[channel]
	if users == nil || nick == "" {
		return ""
	}
	e := users[key(nick)]
	if e == nil {
		return ""
	}
	return prefix(e.modes)
}

// Topic is the last known topic for a channel, or "".
func (s *State) Topic(channel string) string { return s.topics[channel] }

// Snapshot is one channel's users: ops first, then halfops,
// voiced, plain, alpha inside each tier.
func (s *State) Snapshot(channel string) []User {
	rows := []User{}
	for _, e := range s.channels[channel] {
		rows = append(rows, User{
			Nick:   e.nick,
			Modes:  modesStr(e.modes),
			Prefix: prefix(e.modes),
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		ri, rj := 5, 5
		if rows[i].Modes != "" {
			if r, ok := modeRank[rows[i].Modes[0]]; ok {
				ri = r
			} else {
				ri = 99
			}
		}
		if rows[j].Modes != "" {
			if r, ok := modeRank[rows[j].Modes[0]]; ok {
				rj = r
			} else {
				rj = 99
			}
		}
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(rows[i].Nick) < strings.ToLower(rows[j].Nick)
	})
	return rows
}

// SnapshotAll is every channel's snapshot, cleared channels
// included as empty lists (tombstones for the api).
func (s *State) SnapshotAll() map[string][]User {
	out := map[string][]User{}
	for _, ch := range s.Channels() {
		out[ch] = s.Snapshot(ch)
	}
	cleared := make([]string, 0, len(s.cleared))
	for ch := range s.cleared {
		cleared = append(cleared, ch)
	}
	sort.Strings(cleared)
	for _, ch := range cleared {
		if _, ok := out[ch]; !ok {
			out[ch] = []User{}
		}
	}
	return out
}

func (s *State) ensure(channel string) map[string]*entry {
	delete(s.cleared, channel)
	users, ok := s.channels[channel]
	if !ok {
		users = map[string]*entry{}
		s.channels[channel] = users
	}
	return users
}

// Add records a nick in a channel with exactly these modes
// (a rejoin resets modes, as python's add does). reports change.
func (s *State) Add(channel, nick string, modes map[byte]bool) bool {
	if channel == "" || nick == "" {
		return false
	}
	users := s.ensure(channel)
	k := key(nick)
	newModes := map[byte]bool{}
	for m := range modes {
		newModes[m] = true
	}
	if old, ok := users[k]; ok && old.nick == nick && reflect.DeepEqual(old.modes, newModes) {
		return false
	}
	users[k] = &entry{nick: nick, modes: newModes}
	return true
}

func (s *State) Remove(channel, nick string) bool {
	users := s.channels[channel]
	if users == nil {
		return false
	}
	if _, ok := users[key(nick)]; ok {
		delete(users, key(nick))
		return true
	}
	return false
}

func (s *State) RemoveEverywhere(nick string) bool {
	changed := false
	for channel := range s.channels {
		if s.Remove(channel, nick) {
			changed = true
		}
	}
	return changed
}

func (s *State) Rename(oldNick, newNick string) bool {
	if oldNick == "" || newNick == "" {
		return false
	}
	changed := false
	for _, users := range s.channels {
		if e, ok := users[key(oldNick)]; ok {
			delete(users, key(oldNick))
			e.nick = newNick
			users[key(newNick)] = e
			changed = true
		}
	}
	return changed
}

// ApplyMode applies a MODE line to membership; reports change.
func (s *State) ApplyMode(channel, modeStr string) bool {
	if channel == "" {
		return false
	}
	changed := false
	for _, change := range ParseModeLine(modeStr) {
		if _, isUser := modePrefix[change.Letter]; !isUser || change.Target == "" {
			continue
		}
		users := s.ensure(channel)
		k := key(change.Target)
		e, ok := users[k]
		if !ok {
			// mode for someone with no record (missed join, NAMES
			// gap): record them rather than dropping the change.
			e = &entry{nick: change.Target, modes: map[byte]bool{}}
			users[k] = e
		}
		if change.Adding {
			if !e.modes[change.Letter] {
				e.modes[change.Letter] = true
				changed = true
			}
		} else if e.modes[change.Letter] {
			delete(e.modes, change.Letter)
			changed = true
		}
	}
	return changed
}

// NamesBegin starts (or restarts) staging a NAMES reply.
func (s *State) NamesBegin(channel string) {
	s.namesStage[channel] = map[string]*entry{}
}

func (s *State) NamesAdd(channel string, entries []string) {
	stage, ok := s.namesStage[channel]
	if !ok {
		stage = map[string]*entry{}
		s.namesStage[channel] = stage
	}
	for _, raw := range entries {
		if raw == "" {
			continue
		}
		nick, modes := ParseNamesEntry(raw)
		if nick != "" {
			stage[key(nick)] = &entry{nick: nick, modes: modes}
		}
	}
}

// NamesEnd commits a staged NAMES reply as whole membership.
func (s *State) NamesEnd(channel string) bool {
	stage, ok := s.namesStage[channel]
	if !ok {
		return false
	}
	delete(s.namesStage, channel)
	delete(s.cleared, channel)
	old := s.channels[channel]
	if entriesEqual(old, stage) {
		return false
	}
	s.channels[channel] = stage
	return true
}

func entriesEqual(a, b map[string]*entry) bool {
	if len(a) != len(b) {
		return false
	}
	for k, ea := range a {
		eb, ok := b[k]
		if !ok || ea.nick != eb.nick || !reflect.DeepEqual(ea.modes, eb.modes) {
			return false
		}
	}
	return true
}

func (s *State) Clear(channel string) bool {
	delete(s.topics, channel)
	if _, ok := s.channels[channel]; ok {
		delete(s.channels, channel)
		s.cleared[channel] = true
		return true
	}
	return false
}

func (s *State) ClearAll() bool {
	if len(s.channels) == 0 {
		return false
	}
	for ch := range s.channels {
		s.cleared[ch] = true
	}
	s.channels = map[string]map[string]*entry{}
	s.namesStage = map[string]map[string]*entry{}
	s.topics = map[string]string{}
	return true
}

// ApplyEvent feeds one parsed event into the state; reports
// whether the membership snapshot changed.
func (s *State) ApplyEvent(ev *irc.Event) bool {
	channel, nick := ev.Channel, ev.Nick
	switch strings.ToLower(ev.Type) {
	case "join":
		return s.Add(channel, nick, nil)
	case "part":
		return s.Remove(channel, nick)
	case "quit":
		return s.RemoveEverywhere(nick)
	case "nick":
		newNick := ev.Target
		if newNick == "" {
			newNick = ev.Text
		}
		return s.Rename(nick, newNick)
	case "kick":
		victim, _ := ev.Extra["victim"].(string)
		if victim == "" {
			victim = ev.Target
		}
		if victim != "" && s.SelfNick != "" && key(victim) == key(s.SelfNick) {
			// the daemon itself was kicked: channel gone until rejoin.
			return s.Clear(channel)
		}
		if victim == "" {
			return false
		}
		return s.Remove(channel, victim)
	case "mode":
		return s.ApplyMode(channel, ev.Text)
	case "topic":
		if channel != "" {
			s.topics[channel] = ev.Text
		}
		return false // topic is not membership; no snapshot dirty
	case "names":
		if begin, _ := ev.Extra["names_begin"].(bool); begin {
			s.NamesBegin(channel)
		}
		s.NamesAdd(channel, extraNames(ev.Extra["names"]))
		return false // not committed until names_end
	case "names_end":
		return s.NamesEnd(channel)
	}
	return false
}

func extraNames(v any) []string {
	switch names := v.(type) {
	case []string:
		return names
	case []any:
		out := []string{}
		for _, n := range names {
			if s, ok := n.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// ProcessEvent is daemon.py _handle_irc_event steps 1-3, in order:
// membership first, then dm tagging, then role-prefix stamp.
// returns whether membership changed (users snapshot dirty).
// routing (ndjson, burst, ingest) is f5/f6, not here.
func (s *State) ProcessEvent(ev *irc.Event) bool {
	changed := s.ApplyEvent(ev)

	// direct messages have no channel: the conversation IS the
	// sender. only privmsg/action are tagged — a notice dm
	// (nickserv and friends) stays channel-less, or every service
	// notice would open a conversation.
	if (ev.Type == "privmsg" || ev.Type == "action") && ev.Channel == "" && ev.Nick != "" {
		ev.Channel = ev.Nick
	}

	// role prefix frozen at receipt; only chat lines carry one.
	if ev.Type == "privmsg" || ev.Type == "action" || ev.Type == "notice" {
		p := s.PrefixFor(ev.Channel, ev.Nick)
		ev.Prefix = &p
	}
	return changed
}
