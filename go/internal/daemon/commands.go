package daemon

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ozmos343/bownser/go/internal/irc"
	"github.com/ozmos343/bownser/go/internal/sendqueue"
)

// f32 fuller irc command set. one execution shape for both entry
// points: ws control events (hardchats ui) and known slash
// commands arriving as plain message text (kv rollback path,
// future clients). unknown slash stays chat — that is parity,
// not an oversight. every command carries the acting user
// (session user today; f27 routes by it).
//
// control text conventions (action: text):
//   op/deop/voice/devoice: "nick [nick...]" (channel = conversation)
//   kick: "nick [reason...]"   ban/unban: "nick|mask"
//   mode: "+m" / "-o nick" / "#chan +m" (target optional)
//   topic: "new topic" (empty clears via TOPIC #chan :)
//   invite: "nick [#chan]"     whois/nick: "nick"
//   msg/notice: "nick text..." me: "action text"
//   away: "[message]"          back: ""
//   join: "" (conversation is the channel)  part: "[reason]"
//   close: "" (dm only; no irc traffic)     quote: "RAW LINE"
//   raw: "RAW LINE" (f21, same sanitization as quote now)

var (
	nickRe    = regexp.MustCompile(`^[A-Za-z0-9_\-\[\]\\` + "`" + `^{}|]{1,32}$`)
	channelRe = regexp.MustCompile(`^[#&][A-Za-z0-9_\-\[\]\\` + "`" + `^{}|]{1,50}$`)
	modeRe    = regexp.MustCompile(`^[+-][A-Za-z]+$`)
	banMaskRe = regexp.MustCompile(`^[^\s]{1,128}$`)
)

func isChannelName(s string) bool { return channelRe.MatchString(s) }

// cleanArg refuses crlf/null injection in any single-line arg.
func cleanArg(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n\x00") {
		return "", errors.New("control characters not allowed")
	}
	return strings.TrimSpace(s), nil
}

// controlPlan is a validated command ready to dispatch: either a
// send-queue message, or nil message + immediate ack (close).
type controlPlan struct {
	msg *sendqueue.Message
	// side effects applied at dispatch (not at validation, so a
	// journaled item replayed after restart re-applies them):
	uiAdd    string // conversation to add to the ui list
	uiRemove string // conversation to remove
	whois    string // nick to await numerics for
	awayConv string // conversation awaiting 305/306 ("" = none)
	ackNow   bool   // no wire line; ack immediately
}

// buildControl validates action+text in a conversation and
// returns the plan. pure except reading topic for bare /topic
// display (handled by caller via system row, not here).
func (d *Daemon) buildControl(mid, channel, action, text, user string) (*controlPlan, error) {
	text, err := cleanArg(text)
	if err != nil {
		return nil, err
	}
	raw := func(line string) *controlPlan {
		return &controlPlan{msg: &sendqueue.Message{
			ID: mid, Channel: channel, Text: line, Kind: "raw"}}
	}
	needChannel := func() error {
		if !isChannelName(channel) {
			return fmt.Errorf("/%s needs a channel conversation", action)
		}
		return nil
	}
	fields := strings.Fields(text)

	switch action {
	case "join":
		if err := needChannel(); err != nil {
			return nil, err
		}
		p := raw("JOIN " + channel)
		p.uiAdd = channel
		return p, nil
	case "part":
		if err := needChannel(); err != nil {
			return nil, err
		}
		line := "PART " + channel
		if text != "" {
			line += " :" + text
		}
		p := raw(line)
		p.uiRemove = channel
		return p, nil
	case "close":
		if isChannelName(channel) {
			return nil, errors.New("close is for dm conversations; use part for channels")
		}
		return &controlPlan{uiRemove: channel, ackNow: true}, nil
	case "op", "deop", "voice", "devoice":
		if err := needChannel(); err != nil {
			return nil, err
		}
		if len(fields) == 0 || len(fields) > 4 {
			return nil, fmt.Errorf("usage: /%s <nick> [nick...]", action)
		}
		for _, n := range fields {
			if !nickRe.MatchString(n) {
				return nil, fmt.Errorf("bad nick %q", n)
			}
		}
		sign, letter := "+", "o"
		if action == "deop" || action == "devoice" {
			sign = "-"
		}
		if action == "voice" || action == "devoice" {
			letter = "v"
		}
		return raw(fmt.Sprintf("MODE %s %s%s %s", channel, sign,
			strings.Repeat(letter, len(fields)), strings.Join(fields, " "))), nil
	case "kick":
		if err := needChannel(); err != nil {
			return nil, err
		}
		if len(fields) == 0 || !nickRe.MatchString(fields[0]) {
			return nil, errors.New("usage: /kick <nick> [reason]")
		}
		line := "KICK " + channel + " " + fields[0]
		if reason := strings.TrimSpace(strings.TrimPrefix(text, fields[0])); reason != "" {
			line += " :" + reason
		}
		return raw(line), nil
	case "ban", "unban":
		if err := needChannel(); err != nil {
			return nil, err
		}
		if len(fields) != 1 || !banMaskRe.MatchString(fields[0]) {
			return nil, fmt.Errorf("usage: /%s <nick|mask>", action)
		}
		mask := fields[0]
		if nickRe.MatchString(mask) {
			mask += "!*@*"
		}
		sign := "+"
		if action == "unban" {
			sign = "-"
		}
		return raw(fmt.Sprintf("MODE %s %sb %s", channel, sign, mask)), nil
	case "mode":
		target := channel
		args := fields
		if len(args) > 0 && (isChannelName(args[0]) || nickRe.MatchString(args[0])) &&
			len(args) > 1 && modeRe.MatchString(args[1]) {
			target, args = args[0], args[1:]
		}
		if len(args) == 0 || !modeRe.MatchString(args[0]) {
			return nil, errors.New("usage: /mode [#chan] <+modes> [args]")
		}
		for _, a := range args[1:] {
			if !banMaskRe.MatchString(a) {
				return nil, fmt.Errorf("bad mode arg %q", a)
			}
		}
		if !isChannelName(target) && !nickRe.MatchString(target) {
			return nil, errors.New("/mode needs a channel conversation or explicit target")
		}
		return raw("MODE " + target + " " + strings.Join(args, " ")), nil
	case "topic":
		if err := needChannel(); err != nil {
			return nil, err
		}
		return raw("TOPIC " + channel + " :" + text), nil
	case "invite":
		if len(fields) == 0 || len(fields) > 2 || !nickRe.MatchString(fields[0]) {
			return nil, errors.New("usage: /invite <nick> [#chan]")
		}
		target := channel
		if len(fields) == 2 {
			if !isChannelName(fields[1]) {
				return nil, fmt.Errorf("bad channel %q", fields[1])
			}
			target = fields[1]
		}
		if !isChannelName(target) {
			return nil, errors.New("/invite needs a channel")
		}
		return raw("INVITE " + fields[0] + " " + target), nil
	case "whois":
		if len(fields) != 1 || !nickRe.MatchString(fields[0]) {
			return nil, errors.New("usage: /whois <nick>")
		}
		p := raw("WHOIS " + fields[0])
		p.whois = fields[0]
		return p, nil
	case "nick":
		if len(fields) != 1 || !nickRe.MatchString(fields[0]) {
			return nil, errors.New("usage: /nick <newnick>")
		}
		return raw("NICK " + fields[0]), nil
	case "msg", "notice":
		if len(fields) < 2 || !nickRe.MatchString(fields[0]) {
			return nil, fmt.Errorf("usage: /%s <nick> <message>", action)
		}
		body := strings.TrimSpace(strings.TrimPrefix(text, fields[0]))
		kind := "privmsg"
		if action == "notice" {
			kind = "notice"
		}
		p := &controlPlan{msg: &sendqueue.Message{
			ID: mid, Channel: fields[0], Text: body, Kind: kind}}
		if action == "msg" {
			p.uiAdd = fields[0]
		}
		return p, nil
	case "me":
		if text == "" {
			return nil, errors.New("usage: /me <action>")
		}
		return &controlPlan{msg: &sendqueue.Message{
			ID: mid, Channel: channel, Text: text, Kind: "action"}}, nil
	case "away":
		line := "AWAY"
		if text != "" {
			line += " :" + text
		}
		p := raw(line)
		p.awayConv = channel
		return p, nil
	case "back":
		p := raw("AWAY")
		p.awayConv = channel
		return p, nil
	case "quote", "raw":
		line, err := sanitizeQuote(text)
		if err != nil {
			return nil, err
		}
		return raw(line), nil
	}
	return nil, fmt.Errorf("unknown control action %q", action)
}

// sanitizeQuote: the raw escape hatch, auth-scoped like every
// control event. single line, capped, and the QUIT family is
// refused — a client must not be able to kill the daemon's irc
// connection (the bouncer staying connected is the founding
// requirement). everything else is the operator's own session.
func sanitizeQuote(text string) (string, error) {
	line := strings.TrimSpace(strings.ReplaceAll(text, "\x00", ""))
	if line == "" {
		return "", errors.New("usage: /quote <raw irc line>")
	}
	if strings.ContainsAny(line, "\r\n") {
		return "", errors.New("quote is a single line")
	}
	if len(line) > 512 {
		return "", errors.New("quote line too long (512 max)")
	}
	cmd := strings.ToUpper(strings.Fields(line)[0])
	switch cmd {
	case "QUIT", "SQUIT":
		return "", errors.New("/quote " + cmd + " refused: it would drop the bouncer connection")
	}
	return line, nil
}

// executeControl applies dispatch-time side effects and returns
// the queue message (nil when ackNow, already acked here).
func (d *Daemon) executeControl(mid, channel, action, text, user string) (*sendqueue.Message, error) {
	plan, err := d.buildControl(mid, channel, action, text, user)
	if err != nil {
		return nil, err
	}
	if plan.uiAdd != "" {
		d.uiConvAdd(plan.uiAdd)
	}
	if plan.uiRemove != "" {
		d.uiConvRemove(plan.uiRemove)
	}
	// f29: join/part update + persist the channel set (child
	// sessions; primary stays env-configured).
	d.noteChannelJoinPart(action, channel)
	if plan.whois != "" {
		d.awaitWhois(plan.whois, channel)
	}
	if plan.awayConv != "" {
		d.awaitAway(plan.awayConv)
	}
	if plan.ackNow {
		d.handleAck([]string{mid})
		return nil, nil
	}
	return plan.msg, nil
}

// slashCommands is the known set the daemon intercepts when it
// arrives as message text. /ai (f30 shim) and /np keep their own paths in
// submitOutbound and are not here. anything else starting with /
// is chat, verbatim (parity).
var slashCommands = map[string]bool{
	"op": true, "deop": true, "voice": true, "devoice": true,
	"kick": true, "ban": true, "unban": true, "mode": true,
	"topic": true, "invite": true, "whois": true, "nick": true,
	"join": true, "part": true, "msg": true, "me": true,
	"notice": true, "away": true, "back": true, "quote": true,
	"close": true,
}

// parseSlashCommand splits "/op alice" -> ("op", "alice", true)
// for known commands only. bare /topic and /away are commands
// with empty args; /join needs its channel arg handled by the
// caller (conversation changes), so it returns the arg as text.
func parseSlashCommand(text string) (action, arg string, ok bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "/") || strings.HasPrefix(t, "//") {
		return "", "", false
	}
	rest := t[1:]
	name, arg, _ := strings.Cut(rest, " ")
	name = strings.ToLower(name)
	if !slashCommands[name] {
		return "", "", false
	}
	return name, strings.TrimSpace(arg), true
}

// --- whois/away numeric surfacing --------------------------------

type whoisWait struct {
	channel string
	expires time.Time
}

func (d *Daemon) awaitWhois(nick, channel string) {
	d.cmdMu.Lock()
	defer d.cmdMu.Unlock()
	if d.whoisWaits == nil {
		d.whoisWaits = map[string]whoisWait{}
	}
	d.whoisWaits[strings.ToLower(nick)] = whoisWait{
		channel: channel, expires: time.Now().Add(30 * time.Second)}
}

func (d *Daemon) awaitAway(channel string) {
	d.cmdMu.Lock()
	defer d.cmdMu.Unlock()
	d.awayWait = whoisWait{channel: channel,
		expires: time.Now().Add(30 * time.Second)}
}

// publishSystemRow surfaces a daemon-generated line (whois/away
// results, command errors) as a system event in a conversation:
// ws publish + recent ring, never ingest/archive (it is a view
// artifact, not channel traffic — kv history stays clean).
func (d *Daemon) publishSystemRow(channel, text string) {
	ev := &irc.Event{
		ID:      fmt.Sprintf("sys-%d", time.Now().UnixNano()),
		TS:      float64(time.Now().UnixNano()) / 1e9,
		Type:    "system",
		Channel: channel,
		Nick:    d.serverLabel(),
		Target:  channel,
		Text:    text,
	}
	d.recordRecent(channel, ev)
	if d.apiServer != nil {
		d.apiServer.PublishEvent(d.conversationID(channel), ev)
	}
}

// handleNumeric consumes a server numeric event (f32). returns
// true when consumed (all numerics are: they are state/replies,
// never log lines — same rule as names replies).
func (d *Daemon) handleNumeric(ev *irc.Event) bool {
	code, _ := ev.Extra["code"].(string)
	args, _ := ev.Extra["args"].([]string)
	// args[0] is our nick on every numeric we model.
	rest := args
	if len(rest) > 0 {
		rest = rest[1:]
	}
	switch code {
	case "305", "306": // away state replies
		d.cmdMu.Lock()
		wait := d.awayWait
		d.awayWait = whoisWait{}
		d.cmdMu.Unlock()
		if wait.channel != "" && time.Now().Before(wait.expires) {
			text := "you are no longer marked as being away"
			if code == "306" {
				text = "you have been marked as being away"
			}
			d.publishSystemRow(wait.channel, text)
		}
		return true
	case "301", "311", "312", "313", "317", "318", "319", "401", "671":
		if len(rest) == 0 {
			return true
		}
		nick := rest[0]
		d.cmdMu.Lock()
		wait, ok := d.whoisWaits[strings.ToLower(nick)]
		if ok && (code == "318" || code == "401") {
			delete(d.whoisWaits, strings.ToLower(nick))
		}
		d.cmdMu.Unlock()
		if !ok || time.Now().After(wait.expires) {
			return true // unsolicited: dropped, like kv dropped it
		}
		if line := formatWhoisNumeric(code, nick, rest[1:]); line != "" {
			d.publishSystemRow(wait.channel, line)
		}
		return true
	}
	return true
}

func formatWhoisNumeric(code, nick string, a []string) string {
	join := func(parts []string) string { return strings.Join(parts, " ") }
	switch code {
	case "311": // nick user host * :realname
		if len(a) >= 4 {
			return fmt.Sprintf("%s is %s@%s (%s)", nick, a[0], a[1], a[len(a)-1])
		}
	case "312": // nick server :info
		if len(a) >= 1 {
			return fmt.Sprintf("%s is on %s %s", nick, a[0], join(a[1:]))
		}
	case "313":
		return nick + " " + join(a)
	case "317": // nick idle signon :seconds idle
		if len(a) >= 1 {
			return fmt.Sprintf("%s idle %ss", nick, a[0])
		}
	case "319": // nick :channels
		return nick + " channels: " + join(a)
	case "301": // nick :away message
		return nick + " is away: " + join(a)
	case "671":
		return nick + " " + join(a)
	case "401":
		return "no such nick: " + nick
	case "318":
		return "" // end marker: the rows above are the answer
	}
	return nick + " " + join(a)
}

func nilOrErr(bool) error { return nil }

// slashToMessage executes a known slash command arriving as
// message text. /join and /part take their channel from the
// argument (the ui sends control events with the conversation
// already set; text form names it inline). bare /topic shows
// the current topic as a system row instead of clearing it.
// validation errors surface as system rows + ack: the sender
// typed it in this conversation, the answer belongs there.
func (d *Daemon) slashToMessage(mid, channel, action, arg string) *sendqueue.Message {
	target := channel
	switch action {
	case "join":
		name := strings.Fields(arg)
		if len(name) == 0 {
			d.publishSystemRow(channel, "usage: /join #channel")
			d.handleAck([]string{mid})
			return nil
		}
		target = name[0]
		if !strings.HasPrefix(target, "#") && !strings.HasPrefix(target, "&") {
			target = "#" + target
		}
		arg = ""
	case "part":
		if fields := strings.Fields(arg); len(fields) > 0 &&
			(strings.HasPrefix(fields[0], "#") || strings.HasPrefix(fields[0], "&")) {
			target = fields[0]
			arg = strings.TrimSpace(strings.TrimPrefix(arg, fields[0]))
		}
		if isChannelName(target) == false {
			// /part in a dm closes it
			action = "close"
		}
	case "topic":
		if strings.TrimSpace(arg) == "" {
			d.stateMu.Lock()
			topic := d.state.Topic(channel)
			d.stateMu.Unlock()
			if topic == "" {
				topic = "(no topic set)"
			}
			d.publishSystemRow(channel, "topic: "+topic)
			d.handleAck([]string{mid})
			return nil
		}
	}
	msg, err := d.executeControl(mid, target, action, arg, d.userName())
	if err != nil {
		d.publishSystemRow(channel, err.Error())
		d.handleAck([]string{mid})
		return nil
	}
	return msg
}
