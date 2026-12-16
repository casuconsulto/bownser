package apiserver

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// minimal RFC6455 client for tests: masked frames, as browsers send.
type wsClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialWS(t *testing.T, base, path string, headers map[string]string) (*wsClient, int) {
	t.Helper()
	host := strings.TrimPrefix(base, "http://")
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n",
		path, host, b64(key))
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	if _, err := conn.Write([]byte(b.String())); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 101 {
		body, _ := io.ReadAll(resp.Body)
		_ = body
		conn.Close()
		return nil, resp.StatusCode
	}
	return &wsClient{conn: conn, br: br}, 101
}

func b64(b []byte) string {
	const enc = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var out strings.Builder
	for i := 0; i < len(b); i += 3 {
		var v uint32
		n := 0
		for j := 0; j < 3 && i+j < len(b); j++ {
			v = v<<8 | uint32(b[i+j])
			n++
		}
		v <<= uint(8 * (3 - n))
		for j := 0; j < n+1; j++ {
			out.WriteByte(enc[(v>>uint(18-6*j))&63])
		}
		for j := 0; j < 3-n; j++ {
			out.WriteByte('=')
		}
	}
	return out.String()
}

func (c *wsClient) sendFrame(op byte, payload []byte, masked bool) error {
	var hdr []byte
	hdr = append(hdr, 0x80|op)
	maskBit := byte(0)
	if masked {
		maskBit = 0x80
	}
	switch {
	case len(payload) < 126:
		hdr = append(hdr, maskBit|byte(len(payload)))
	case len(payload) < 65536:
		hdr = append(hdr, maskBit|126, byte(len(payload)>>8), byte(len(payload)))
	default:
		hdr = append(hdr, maskBit|127)
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(len(payload)))
		hdr = append(hdr, l[:]...)
	}
	body := append([]byte(nil), payload...)
	if masked {
		mask := []byte{1, 2, 3, 4}
		hdr = append(hdr, mask...)
		for i := range body {
			body[i] ^= mask[i%4]
		}
	}
	_, err := c.conn.Write(append(hdr, body...))
	return err
}

func (c *wsClient) send(v any) {
	data, _ := json.Marshal(v)
	if err := c.sendFrame(1, data, true); err != nil {
		panic(err)
	}
}

// recv reads one server frame; returns opcode + payload.
func (c *wsClient) recv() (byte, []byte, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	h := make([]byte, 2)
	if _, err := io.ReadFull(c.br, h); err != nil {
		return 0, nil, err
	}
	op := h[0] & 0x0f
	length := int64(h[1] & 0x7f)
	switch length {
	case 126:
		var l [2]byte
		if _, err := io.ReadFull(c.br, l[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(l[:]))
	case 127:
		var l [8]byte
		if _, err := io.ReadFull(c.br, l[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(l[:]))
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	return op, payload, nil
}

func (c *wsClient) recvJSON(t *testing.T) map[string]any {
	t.Helper()
	op, payload, err := c.recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if op != 1 {
		t.Fatalf("opcode %d payload %s", op, payload)
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatalf("json %s: %v", payload, err)
	}
	return m
}

func pubsubServer(t *testing.T, mutate func(*Options)) (*Server, *httptest.Server) {
	t.Helper()
	opts := Options{
		PasscodeHash: hashOf("correct horse"),
		Secret:       "test-secret",
		MachineToken: "machine-token-123",
		State:        fakeState{},
	}
	if mutate != nil {
		mutate(&opts)
	}
	s := New(opts)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return s, srv
}

func bearer() map[string]string {
	return map[string]string{"Authorization": "Bearer machine-token-123"}
}

func TestWSAuthBeforeUpgrade(t *testing.T) {
	_, srv := pubsubServer(t, nil)
	if _, code := dialWS(t, srv.URL, "/ws", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if _, code := dialWS(t, srv.URL, "/ws", map[string]string{"Authorization": "Bearer wrong"}); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	if _, code := dialWS(t, srv.URL, "/ws", map[string]string{
		"Authorization": "Bearer machine-token-123",
		"Origin":        "https://evil.example",
	}); code != 403 {
		t.Fatalf("cross origin: %d", code)
	}
	c, code := dialWS(t, srv.URL, "/ws", bearer())
	if code != 101 {
		t.Fatalf("authed: %d", code)
	}
	defer c.conn.Close()
	hello := c.recvJSON(t)
	if hello["type"] != "hello" || hello["seq"] == nil || hello["status"] == nil || hello["conversations"] == nil {
		t.Fatalf("hello shape: %v", hello)
	}
}

func TestWSPublishAndFilter(t *testing.T) {
	s, srv := pubsubServer(t, nil)
	c, _ := dialWS(t, srv.URL, "/ws", bearer())
	defer c.conn.Close()
	_ = c.recvJSON(t) // hello

	s.PublishEvent("irc:irc.example:#tcpdirect", map[string]any{"type": "privmsg", "text": "hi"})
	env := c.recvJSON(t)
	if env["type"] != "event" || env["conversation"] != "irc:irc.example:#tcpdirect" {
		t.Fatalf("event env: %v", env)
	}
	seq1 := env["seq"].(float64)

	s.PublishUsers("irc:irc.example:#tcpdirect", []map[string]any{{"nick": "oz", "modes": "o", "prefix": "@"}})
	env = c.recvJSON(t)
	if env["type"] != "users" || env["seq"].(float64) <= seq1 {
		t.Fatalf("users env: %v", env)
	}

	// filter to dm only: channel event skipped, status delivered
	c.send(map[string]any{"type": "subscribe", "conversations": []string{"irc:irc.example:alice"}})
	ack := c.recvJSON(t)
	if ack["type"] != "subscribed" {
		t.Fatalf("subscribe ack: %v", ack)
	}
	s.PublishEvent("irc:irc.example:#tcpdirect", map[string]any{"type": "privmsg", "text": "skip me"})
	s.PublishStatus()
	env = c.recvJSON(t)
	if env["type"] != "status" {
		t.Fatalf("expected status after filtered event, got %v", env)
	}
}

func TestWSClientPublishAndMarkRead(t *testing.T) {
	var got []Command
	s, srv := pubsubServer(t, func(o *Options) {
		o.OnCommand = func(cmd Command) error { got = append(got, cmd); return nil }
	})
	_ = s
	c1, _ := dialWS(t, srv.URL, "/ws", bearer())
	defer c1.conn.Close()
	_ = c1.recvJSON(t)
	c2, _ := dialWS(t, srv.URL, "/ws", bearer())
	defer c2.conn.Close()
	_ = c2.recvJSON(t)

	c1.send(map[string]any{"type": "message", "client_id": "m1",
		"conversation": "irc:irc.example:#tcpdirect", "text": "hello"})
	ack := c1.recvJSON(t)
	if ack["type"] != "ack" || ack["client_id"] != "m1" || ack["ok"] != true {
		t.Fatalf("ack: %v", ack)
	}
	if len(got) != 1 || got[0].Text != "hello" || got[0].Conversation != "irc:irc.example:#tcpdirect" {
		t.Fatalf("command: %+v", got)
	}

	c1.send(map[string]any{"type": "mark_read",
		"conversation": "irc:irc.example:#tcpdirect", "event_id": "ev9"})
	// c2 sees the broadcast; c1 gets ack
	b := c2.recvJSON(t)
	if b["type"] != "mark_read" || b["event_id"] != "ev9" {
		t.Fatalf("mark_read broadcast: %v", b)
	}
	if s.MarkRead("oz", "irc:irc.example:#tcpdirect") != "ev9" {
		t.Fatal("mark-read not stored")
	}
}

func TestWSResumeReplayAndResync(t *testing.T) {
	s, srv := pubsubServer(t, func(o *Options) { o.ReplaySize = 3 })
	for i := 0; i < 5; i++ {
		s.PublishEvent("irc:irc.example:#tcpdirect", map[string]any{"n": i})
	}
	// seq now 5, buffer holds 3,4,5. resume from 3 -> replay 4,5
	c, code := dialWS(t, srv.URL, "/ws?last_seq=3", bearer())
	if code != 101 {
		t.Fatalf("resume dial %d", code)
	}
	defer c.conn.Close()
	hello := c.recvJSON(t)
	if hello["type"] != "hello" {
		t.Fatalf("hello %v", hello)
	}
	for _, want := range []float64{4, 5} {
		env := c.recvJSON(t)
		if env["seq"].(float64) != want {
			t.Fatalf("replay seq %v want %v", env["seq"], want)
		}
	}
	// resume from 1: gap -> resync after hello
	c2, _ := dialWS(t, srv.URL, "/ws?last_seq=1", bearer())
	defer c2.conn.Close()
	_ = c2.recvJSON(t)
	env := c2.recvJSON(t)
	if env["type"] != "resync" {
		t.Fatalf("expected resync, got %v", env)
	}
	// resume ahead of server -> resync too
	c3, _ := dialWS(t, srv.URL, "/ws?last_seq=999", bearer())
	defer c3.conn.Close()
	_ = c3.recvJSON(t)
	if env := c3.recvJSON(t); env["type"] != "resync" {
		t.Fatalf("ahead: %v", env)
	}
}

func TestWSSlowConsumerDropped(t *testing.T) {
	s, srv := pubsubServer(t, func(o *Options) { o.ConnBuffer = 4 })
	slow, _ := dialWS(t, srv.URL, "/ws", bearer())
	defer slow.conn.Close()
	// never read slow. publish enough to overflow socket+buffer.
	payload := map[string]any{"text": strings.Repeat("x", 4096)}
	for i := 0; i < 200; i++ {
		s.PublishEvent("irc:irc.example:#tcpdirect", payload)
	}
	// publisher never blocked (we got here). server should drop slow:
	// draining eventually hits close/eof rather than 200 messages.
	_ = slow.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgs := 0
	for {
		op, _, err := slow.recv()
		if err != nil {
			break
		}
		if op == 8 {
			break
		}
		msgs++
		if msgs > 200 {
			t.Fatal("slow consumer received everything; not dropped")
		}
	}
	// other clients still work
	c, code := dialWS(t, srv.URL, "/ws", bearer())
	if code != 101 {
		t.Fatalf("fresh dial %d", code)
	}
	defer c.conn.Close()
	if hello := c.recvJSON(t); hello["type"] != "hello" {
		t.Fatalf("hello %v", hello)
	}
}

func TestWSRateLimitAndFraming(t *testing.T) {
	_, srv := pubsubServer(t, func(o *Options) {
		o.PublishLimitPerMinute = 3
		o.OnCommand = func(cmd Command) error { return nil }
	})
	c, _ := dialWS(t, srv.URL, "/ws", bearer())
	defer c.conn.Close()
	_ = c.recvJSON(t)
	errors := 0
	for i := 0; i < 6; i++ {
		c.send(map[string]any{"type": "message", "client_id": fmt.Sprint(i),
			"conversation": "irc:irc.example:#tcpdirect", "text": "x"})
		env := c.recvJSON(t)
		if env["type"] == "error" {
			errors++
		}
	}
	if errors == 0 {
		t.Fatal("rate limit never refused")
	}
	// ping -> pong
	if err := c.sendFrame(9, []byte("hb"), true); err != nil {
		t.Fatal(err)
	}
	op, payload, err := c.recv()
	if err != nil || op != 10 || string(payload) != "hb" {
		t.Fatalf("pong op=%d payload=%s err=%v", op, payload, err)
	}
	// bad json -> error envelope, connection survives
	_ = c.sendFrame(1, []byte("{nope"), true)
	if env := c.recvJSON(t); env["type"] != "error" {
		t.Fatalf("bad json: %v", env)
	}
	// unmasked frame -> close
	c2, _ := dialWS(t, srv.URL, "/ws", bearer())
	defer c2.conn.Close()
	_ = c2.recvJSON(t)
	_ = c2.sendFrame(1, []byte(`{"type":"ping"}`), false)
	op, _, err = c2.recv()
	if err == nil && op != 8 {
		t.Fatalf("unmasked: op %d err %v", op, err)
	}
}
