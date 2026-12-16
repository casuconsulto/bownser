package irc

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ClientConfig mirrors IrcClient.__init__.
type ClientConfig struct {
	Server   string
	Port     int
	TLS      bool
	Nick     string
	User     string
	Realname string
	Channels []string
	SASLUser string // empty = unset
	SASLPass string
	// NickServPass (f27): identify password when it differs
	// from the sasl password; empty = SASLPass (legacy shape).
	NickServPass string
	// StrictNick (f28): child identities (tacitus) never fall
	// back to an alt nick on 433 and never continue
	// unidentified on sasl failure — disconnect with a fatal
	// reason the supervisor stops on, nobody ghosted. the
	// primary (oz) keeps legacy alt-nick/continue behavior.
	StrictNick bool
	OnEvent    func(*Event) error
	// OnRawLine, when set, receives every inbound line as
	// received (cap/sasl/ping included) before handling.
	// holder mode forwards these to the brain; it must not
	// block the read loop.
	OnRawLine func(string)
	// Logf receives the python logger's lines ("IRC >> ...",
	// "IRC << ...", registration notes). nil = std log.
	Logf func(format string, args ...any)
}

// Client is IrcClient: tls+sni, sasl plain, nickserv fallback,
// ping/pong, auto-join, structured event dispatch.
type Client struct {
	cfg ClientConfig

	mu             sync.Mutex
	conn           net.Conn
	reader         *bufio.Reader
	nick           string
	connected      bool
	registered     bool
	saslInProgress bool
	fatal          string // f28 strict-identity stop reason
	writeMu        sync.Mutex
}

func NewClient(cfg ClientConfig) *Client {
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	return &Client{cfg: cfg, nick: cfg.Nick}
}

func (c *Client) logf(format string, args ...any) { c.cfg.Logf(format, args...) }

func (c *Client) Nick() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nick
}

// SetNick tracks an own-nick change confirmed by the server
// (f32 /nick): status, echoes, and reconnect registration all
// read Nick(), so one setter keeps them true.
func (c *Client) SetNick(nick string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nick = nick
}

func (c *Client) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected && c.conn != nil
}

func (c *Client) IsRegistered() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.registered
}

// Fatal is the f28 strict-identity stop reason (433 / sasl
// failure), empty when none. the supervisor stops retrying while
// it is set; re-enabling the user clears it.
func (c *Client) Fatal() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fatal
}

func (c *Client) ClearFatal() {
	c.mu.Lock()
	c.fatal = ""
	c.mu.Unlock()
}

// setFatal records the reason and drops the connection.
func (c *Client) setFatal(reason string) {
	c.mu.Lock()
	c.fatal = reason
	c.mu.Unlock()
	c.logf("IRC strict identity stop: %s (disconnecting, no alt nick, no unidentified join)", reason)
	c.Disconnect()
}

// SetChannels updates the auto-join set (f29 join/part
// persistence): reconnects and kill-switch re-enables rejoin
// exactly the persisted set.
func (c *Client) SetChannels(channels []string) {
	c.mu.Lock()
	c.cfg.Channels = append([]string(nil), channels...)
	c.mu.Unlock()
}

var identScrub = regexp.MustCompile(`[^a-zA-Z0-9_\-.]`)

// Connect mirrors connect(): dial (tls with sni when configured),
// then cap negotiation + nick/user registration lines.
//
// faithful divergence warning: python builds its ssl context with
// check_hostname=False and CERT_NONE, so the go tls config is
// InsecureSkipVerify with ServerName set for sni. that is the live
// behavior being ported, not an endorsement; tightening it is a
// deliberate behavior change for oz to call, not a port fix.
func (c *Client) Connect(ctx context.Context) error {
	addr := net.JoinHostPort(c.cfg.Server, strconv.Itoa(c.cfg.Port))
	c.logf("Connecting to %s:%d (TLS=%v)...", c.cfg.Server, c.cfg.Port, c.cfg.TLS)
	var conn net.Conn
	var err error
	dialer := &net.Dialer{}
	if c.cfg.TLS {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config: &tls.Config{
				ServerName:         c.cfg.Server, // sni
				InsecureSkipVerify: true,         // python CERT_NONE, see above
			},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}

	c.mu.Lock()
	c.conn = conn
	c.reader = bufio.NewReader(conn)
	c.connected = true
	c.registered = false
	c.mu.Unlock()
	c.logf("TCP socket established with %s:%d", c.cfg.Server, c.cfg.Port)

	// irc servers reject brackets in USER ident.
	cleanUser := identScrub.ReplaceAllString(c.cfg.User, "_")
	if cleanUser == "" {
		cleanUser = "bouncer"
	}

	if c.cfg.SASLUser != "" && c.cfg.SASLPass != "" {
		c.mu.Lock()
		c.saslInProgress = true
		c.mu.Unlock()
		if err := c.SendRaw("CAP LS 302"); err != nil {
			return err
		}
		if err := c.SendRaw("CAP REQ :sasl"); err != nil {
			return err
		}
	} else {
		if err := c.SendRaw("CAP LS 302"); err != nil {
			return err
		}
		if err := c.SendRaw("CAP END"); err != nil {
			return err
		}
	}
	if err := c.SendRaw("NICK " + c.Nick()); err != nil {
		return err
	}
	return c.SendRaw(fmt.Sprintf("USER %s 0 * :%s", cleanUser, c.cfg.Realname))
}

// SendRaw mirrors send_raw: crlf stripped, secrets masked in logs,
// error when the socket is down.
func (c *Client) SendRaw(line string) error {
	clean := strings.ReplaceAll(strings.ReplaceAll(line, "\r", ""), "\n", "")
	if strings.HasPrefix(clean, "AUTHENTICATE ") && clean != "AUTHENTICATE PLAIN" {
		c.logf("IRC >> AUTHENTICATE [MASKED]")
	} else if strings.Contains(clean, "NickServ :IDENTIFY") {
		c.logf("IRC >> PRIVMSG NickServ :IDENTIFY [MASKED]")
	} else {
		c.logf("IRC >> %s", clean)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return errors.New("IRC socket is not connected")
	}
	_, err := conn.Write([]byte(clean + "\r\n"))
	return err
}

// JoinChannels mirrors join_channels.
func (c *Client) JoinChannels() error {
	for _, ch := range c.cfg.Channels {
		ch = strings.TrimSpace(ch)
		if ch == "" {
			continue
		}
		c.logf("Joining channel: %s", ch)
		if err := c.SendRaw("JOIN " + ch); err != nil {
			return err
		}
	}
	return nil
}

// decodeLine mirrors the read loop's utf-8 with latin-1 fallback.
func decodeLine(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	runes := make([]rune, len(b))
	for i, c := range b {
		runes[i] = rune(c) // latin-1 byte -> same code point
	}
	return string(runes)
}

// ReadLoop mirrors run_read_loop: read lines until eof/error/ctx
// cancel, dispatch each, then disconnect (polite quit included,
// exactly as python's loop-end disconnect does).
func (c *Client) ReadLoop(ctx context.Context) {
	c.mu.Lock()
	conn, reader := c.conn, c.reader
	c.mu.Unlock()
	if conn == nil || reader == nil {
		return
	}
	// ctx cancel wakes the read with a deadline, not a close:
	// Disconnect below still has to write the polite QUIT on this
	// socket (python disconnect() sends QUIT before closing).
	stop := context.AfterFunc(ctx, func() { conn.SetReadDeadline(time.Now()) })
	defer stop()
	for {
		lineBytes, err := reader.ReadBytes('\n')
		// partial tail at eof is discarded, never dispatched;
		// overlong lines are truncated to a sane cap.
		if err == nil && len(lineBytes) > 0 {
			if len(lineBytes) > 8192 {
				lineBytes = lineBytes[:8192]
			}
			line := strings.TrimRight(decodeLine(lineBytes), "\r\n")
			if line != "" {
				c.logf("IRC << %s", line)
				c.handleLine(line)
			}
		}
		if err != nil {
			if ctx.Err() == nil {
				c.logf("IRC connection closed by remote host (EOF): %v", err)
			}
			break
		}
	}
	c.Disconnect()
}

// handleLine mirrors _handle_line, branch for branch.
func (c *Client) handleLine(line string) {
	if c.cfg.OnRawLine != nil {
		c.cfg.OnRawLine(line)
	}
	// 1. automatic ping/pong
	if strings.HasPrefix(line, "PING") {
		token := ""
		if i := strings.IndexByte(line, ' '); i >= 0 {
			token = line[i+1:]
		}
		if err := c.SendRaw("PONG " + token); err != nil {
			c.logf("IRC pong failed: %v", err)
		}
		return
	}

	// 2. server ERROR line: log, keep going
	if strings.HasPrefix(line, "ERROR") || strings.Contains(line, " ERROR :") {
		c.logf("IRC Server Notice: %s", line)
	}

	// 3. capability negotiation & sasl
	if strings.Contains(line, " CAP ") {
		parts := strings.Fields(line)
		has := func(want string) bool {
			for _, p := range parts {
				if p == want {
					return true
				}
			}
			return false
		}
		mentionsSASL := false
		for _, p := range parts {
			if strings.Contains(strings.ToLower(p), "sasl") {
				mentionsSASL = true
			}
		}
		if has("ACK") && mentionsSASL {
			c.logf("SASL capability acknowledged by server, sending AUTHENTICATE PLAIN...")
			_ = c.SendRaw("AUTHENTICATE PLAIN")
			return
		} else if has("NAK") && mentionsSASL {
			c.setSASLInProgress(false)
			if c.cfg.StrictNick {
				c.setFatal("sasl capability NAKed by server")
				return
			}
			c.logf("SASL capability NAKed by server (not supported or disabled). Ending CAP negotiation.")
			_ = c.SendRaw("CAP END")
			return
		}
	}

	if c.isSASLInProgress() {
		switch {
		case strings.HasPrefix(line, "AUTHENTICATE +") ||
			strings.HasPrefix(line, "AUTHENTICATE :+") ||
			strings.Contains(line, " AUTHENTICATE :+") ||
			strings.Contains(line, " AUTHENTICATE +"):
			c.logf("Server requested SASL credentials, sending base64 PLAIN auth...")
			auth := c.cfg.SASLUser + "\x00" + c.cfg.SASLUser + "\x00" + c.cfg.SASLPass
			_ = c.SendRaw("AUTHENTICATE " + base64.StdEncoding.EncodeToString([]byte(auth)))
			return
		case strings.Contains(line, " 903 "): // RPL_SASLSUCCESS
			c.logf("SASL authentication successful (903 received)")
			c.setSASLInProgress(false)
			_ = c.SendRaw("CAP END")
		case strings.Contains(line, " 904 ") || strings.Contains(line, " 905 ") ||
			strings.Contains(line, " 906 "): // ERR_SASLFAIL et al
			c.setSASLInProgress(false)
			if c.cfg.StrictNick {
				code := "904"
				for _, cand := range []string{"905", "906"} {
					if strings.Contains(line, " "+cand+" ") {
						code = cand
					}
				}
				c.setFatal("sasl authentication rejected (" + code + ")")
				return
			}
			c.logf("SASL authentication rejected by server: %s. Continuing registration...", line)
			_ = c.SendRaw("CAP END")
		case strings.HasPrefix(line, "AUTHENTICATE *") ||
			strings.Contains(line, " AUTHENTICATE *"):
			c.setSASLInProgress(false)
			if c.cfg.StrictNick {
				c.setFatal("sasl authentication aborted by server")
				return
			}
			c.logf("SASL authentication aborted by server: %s", line)
			_ = c.SendRaw("CAP END")
		}
	}

	// 4. RPL_WELCOME (001) -> registered
	if strings.Contains(line, " 001 ") {
		c.mu.Lock()
		c.registered = true
		c.mu.Unlock()
		c.logf("IRC registration complete (001 RPL_WELCOME received)")
		identifyPass := c.cfg.NickServPass
		if identifyPass == "" {
			identifyPass = c.cfg.SASLPass
		}
		if identifyPass != "" {
			c.logf("Sending NickServ identification fallback...")
			_ = c.SendRaw("PRIVMSG NickServ :IDENTIFY " + identifyPass)
		}
		_ = c.JoinChannels()
	}

	// 5. nick collision (433) before registration
	c.mu.Lock()
	registered := c.registered
	c.mu.Unlock()
	if strings.Contains(line, " 433 ") && !registered {
		if c.cfg.StrictNick {
			c.setFatal("433 nick " + c.Nick() + " already in use")
			return
		}
		c.mu.Lock()
		alt := fmt.Sprintf("%s_%d", c.nick, 10+rand.IntN(90)) // randint(10, 99)
		old := c.nick
		c.nick = alt
		c.mu.Unlock()
		c.logf("Nick '%s' in use, trying '%s'", old, alt)
		_ = c.SendRaw("NICK " + alt)
	}

	// 6. structured event dispatch; handler errors never kill the loop
	if ev := ParseLine(line); ev != nil && c.cfg.OnEvent != nil {
		if err := c.cfg.OnEvent(ev); err != nil {
			c.logf("Error in on_event handler: %v", err)
		}
	}
}

func (c *Client) isSASLInProgress() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saslInProgress
}

func (c *Client) setSASLInProgress(v bool) {
	c.mu.Lock()
	c.saslInProgress = v
	c.mu.Unlock()
}

// Disconnect mirrors disconnect(): polite QUIT, then close.
// idempotent; safe after the read loop already tore down.
func (c *Client) Disconnect() {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.reader = nil
	c.connected = false
	c.registered = false
	c.mu.Unlock()
	if conn != nil {
		c.writeMu.Lock()
		_, _ = conn.Write([]byte("QUIT :Bouncer disconnecting\r\n"))
		c.writeMu.Unlock()
		conn.Close()
	}
	c.logf("IRC connection closed")
}
