package apiserver

// minimal RFC6455 websocket server, stdlib only.
//
// dep decision (f21, labeled): golang.org/x/net/websocket is not
// stdlib and is effectively unmaintained for new use; gorilla/
// coder websocket are fine libraries but pull a dependency into a
// zero-dep module for a protocol surface we use narrowly (text
// json envelopes, ping/pong, close, fragmentation). the server
// half of RFC6455 needed here is ~200 lines, fully test-covered
// below, and the risky parts (masking, length tiers, control
// frames) are exactly what the tests pin. smallest trustworthy
// surface: implement, don't vendor. revisit if we ever need
// permessage-deflate or client-side ws in go (tui f16 may).
//
// server rules enforced: client frames must be masked, control
// frames unfragmented and <=125 bytes, message cap, utf-8 not
// validated beyond json decode (json is the payload contract).

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	wsOpContinuation = 0
	wsOpText         = 1
	wsOpBinary       = 2
	wsOpClose        = 8
	wsOpPing         = 9
	wsOpPong         = 10
)

const wsMaxMessage = 64 << 10

var errWSClosed = errors.New("websocket closed")

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

func wsAcceptKey(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// upgradeWS validates the handshake and hijacks. caller has
// already authenticated (auth before upgrade, spec).
func upgradeWS(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !headerHasToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" ||
		r.Header.Get("Sec-WebSocket-Key") == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "bad websocket handshake"})
		return nil, errors.New("bad handshake")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeJSON(w, 500, map[string]any{"ok": false, "error": "hijack unsupported"})
		return nil, errors.New("hijack unsupported")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + wsAcceptKey(r.Header.Get("Sec-WebSocket-Key")) + "\r\n"
	// f24: browser clients offer "bownser.bearer, <token>"; select
	// the name back (browsers abort if none of their offered
	// protocols is selected), never echo the token itself.
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			if strings.TrimSpace(p) == wsBearerProtocol {
				resp += "Sec-WebSocket-Protocol: " + wsBearerProtocol + "\r\n"
			}
		}
	}
	resp += "\r\n"
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := brw.WriteString(resp); err != nil {
		conn.Close()
		return nil, err
	}
	if err := brw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, br: brw.Reader}, nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// readMessage returns one complete text/binary message,
// answering pings and handling close internally.
func (c *wsConn) readMessage() ([]byte, error) {
	var msg []byte
	var msgOp byte
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch op {
		case wsOpPing:
			if err := c.writeFrame(wsOpPong, payload); err != nil {
				return nil, err
			}
		case wsOpPong:
			// liveness only; read deadline refreshed per frame
		case wsOpClose:
			_ = c.writeFrame(wsOpClose, payload)
			return nil, errWSClosed
		case wsOpText, wsOpBinary:
			if msg != nil {
				return nil, c.fail(1002, "new message before fragment end")
			}
			msgOp = op
			msg = append(msg, payload...)
			if len(msg) > wsMaxMessage {
				return nil, c.fail(1009, "message too big")
			}
			if fin {
				_ = msgOp
				return msg, nil
			}
		case wsOpContinuation:
			if msg == nil {
				return nil, c.fail(1002, "continuation without start")
			}
			msg = append(msg, payload...)
			if len(msg) > wsMaxMessage {
				return nil, c.fail(1009, "message too big")
			}
			if fin {
				return msg, nil
			}
		default:
			return nil, c.fail(1002, "unknown opcode")
		}
	}
}

func (c *wsConn) fail(code uint16, reason string) error {
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload, code)
	copy(payload[2:], reason)
	_ = c.writeFrame(wsOpClose, payload)
	return errWSClosed
}

func (c *wsConn) readFrame() (bool, byte, []byte, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	h := make([]byte, 2)
	if _, err := io.ReadFull(c.br, h); err != nil {
		return false, 0, nil, err
	}
	fin := h[0]&0x80 != 0
	op := h[0] & 0x0f
	if h[0]&0x70 != 0 {
		return false, 0, nil, c.fail(1002, "rsv bits set")
	}
	masked := h[1]&0x80 != 0
	length := int64(h[1] & 0x7f)
	switch length {
	case 126:
		var l [2]byte
		if _, err := io.ReadFull(c.br, l[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(l[:]))
	case 127:
		var l [8]byte
		if _, err := io.ReadFull(c.br, l[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(l[:]))
	}
	if !masked {
		return false, 0, nil, c.fail(1002, "client frames must be masked")
	}
	if op >= wsOpClose && (!fin || length > 125) {
		return false, 0, nil, c.fail(1002, "bad control frame")
	}
	if length < 0 || length > wsMaxMessage {
		return false, 0, nil, c.fail(1009, "message too big")
	}
	mask := make([]byte, 4)
	if _, err := io.ReadFull(c.br, mask); err != nil {
		return false, 0, nil, err
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return fin, op, payload, nil
}

func (c *wsConn) writeFrame(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var hdr []byte
	hdr = append(hdr, 0x80|op)
	switch {
	case len(payload) < 126:
		hdr = append(hdr, byte(len(payload)))
	case len(payload) < 65536:
		hdr = append(hdr, 126, byte(len(payload)>>8), byte(len(payload)))
	default:
		hdr = append(hdr, 127)
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(len(payload)))
		hdr = append(hdr, l[:]...)
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	_, err := c.conn.Write(payload)
	return err
}

func (c *wsConn) writeText(payload []byte) error {
	return c.writeFrame(wsOpText, payload)
}

func (c *wsConn) close(code uint16, reason string) {
	_ = c.fail(code, reason)
	_ = c.conn.Close()
}
