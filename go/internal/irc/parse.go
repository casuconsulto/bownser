package irc

import "strings"

// isChannelTarget mirrors target.startswith(("#", "&", "!", "+")).
func isChannelTarget(target string) bool {
	return strings.HasPrefix(target, "#") || strings.HasPrefix(target, "&") ||
		strings.HasPrefix(target, "!") || strings.HasPrefix(target, "+")
}

// ParseLine mirrors parse_irc_line: one raw protocol line into a
// structured event, or nil for anything the python parser drops
// (empty lines, numerics it doesn't model, short arg lists).
//
// the trailing parameter (after the first " :") is kept verbatim —
// leading whitespace and irc formatting bytes survive, which the
// art/burst pipeline downstream depends on.
func ParseLine(line string) *Event {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil
	}

	raw := line
	prefix := ""
	if strings.HasPrefix(line, ":") {
		rest := line[1:]
		if i := strings.IndexByte(rest, ' '); i >= 0 {
			prefix, line = rest[:i], rest[i+1:]
		} else {
			prefix, line = rest, ""
		}
	}

	var params []string
	if i := strings.Index(line, " :"); i >= 0 {
		params = strings.Fields(line[:i])
		params = append(params, line[i+2:])
	} else {
		params = strings.Fields(line)
	}
	if len(params) == 0 {
		return nil
	}

	command := strings.ToUpper(params[0])
	args := params[1:]

	nick := ""
	if prefix != "" {
		if i := strings.IndexByte(prefix, '!'); i >= 0 {
			nick = prefix[:i]
		} else if i := strings.IndexByte(prefix, '@'); i >= 0 {
			nick = prefix[:i]
		} else {
			nick = prefix
		}
	}

	ev := &Event{ID: newEventID(), TS: nowTS(), Nick: nick, Raw: raw}

	switch {
	case command == "PRIVMSG" && len(args) >= 2:
		target, text := args[0], args[1]
		if isChannelTarget(target) {
			ev.Channel = target
		}
		ev.Target = target
		// CTCP ACTION (\x01ACTION text\x01)
		if strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01") {
			ev.Type = "action"
			ev.Text = text[8 : len(text)-1]
		} else {
			ev.Type = "privmsg"
			ev.Text = text
		}

	case command == "NOTICE" && len(args) >= 2:
		target := args[0]
		if isChannelTarget(target) {
			ev.Channel = target
		}
		ev.Type = "notice"
		ev.Target = target
		ev.Text = args[1]

	case command == "JOIN" && len(args) >= 1:
		channel := strings.TrimLeft(args[0], ":")
		ev.Type = "join"
		ev.Channel = channel
		ev.Target = channel

	case command == "PART" && len(args) >= 1:
		ev.Type = "part"
		ev.Channel = args[0]
		ev.Target = args[0]
		if len(args) > 1 {
			ev.Text = args[1]
		}

	case command == "QUIT":
		ev.Type = "quit"
		if len(args) > 0 {
			ev.Text = args[0]
		}

	case command == "NICK" && len(args) >= 1:
		ev.Type = "nick"
		ev.Target = args[0]
		ev.Text = args[0]

	case command == "TOPIC" && len(args) >= 2:
		ev.Type = "topic"
		ev.Channel = args[0]
		ev.Target = args[0]
		ev.Text = args[1]

	case command == "332" && len(args) >= 3:
		// RPL_TOPIC: <nick> <channel> :<topic>
		ev.Type = "topic"
		ev.Channel = args[1]
		ev.Target = args[1]
		ev.Text = args[2]
		// 332 is a state reply (join/refresh), not a topic change:
		// daemon updates state, never emits a row (dec 16 2026
		// brain-refresh repeats).
		ev.Extra = map[string]any{"topic_reply": true}

	case command == "MODE" && len(args) >= 2:
		ev.Type = "mode"
		ev.Channel = args[0]
		ev.Target = args[0]
		ev.Text = strings.Join(args[1:], " ")

	case command == "KICK" && len(args) >= 2:
		ev.Type = "kick"
		ev.Channel = args[0]
		ev.Target = args[1]
		if len(args) > 2 {
			ev.Text = args[2]
		}
		ev.Extra = map[string]any{"victim": args[1]}

	case command == "353" && len(args) >= 4:
		// RPL_NAMREPLY: <mynick> <symbol> <channel> :<names>.
		// staged by channel state, committed on 366, so a
		// multi-message reply never shows a half-built list.
		ev.Type = "names"
		ev.Channel = args[2]
		ev.Nick = ""
		ev.Target = args[2]
		names := []string{}
		if args[3] != "" {
			names = strings.Fields(args[3])
		}
		ev.Extra = map[string]any{"names": names}

	case command == "366" && len(args) >= 2:
		// RPL_ENDOFNAMES: <mynick> <channel> :End of /NAMES list
		ev.Type = "names_end"
		ev.Channel = args[1]
		ev.Nick = ""
		ev.Target = args[1]

	default:
		// f32: modelled numerics (whois/away replies) become
		// numeric events for the daemon to surface as system
		// rows; every other numeric stays dropped, as before.
		switch command {
		case "301", "305", "306", "311", "312", "313", "317",
			"318", "319", "401", "671":
			ev.Type = "numeric"
			ev.Extra = map[string]any{"code": command, "args": args}
		default:
			return nil
		}
	}
	return ev
}
