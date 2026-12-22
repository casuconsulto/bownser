// /np now-playing, translated from tests/test_now_playing.py.
package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/casuconsulto/bownser/go/internal/apiclient"
	"github.com/casuconsulto/bownser/go/internal/sendqueue"
)

func TestParseNPCommand(t *testing.T) {
	for _, text := range []string{"/np", "/np   ", "  /np  "} {
		if withLink, ok := parseNPCommand(text); !ok || withLink {
			t.Fatalf("parse %q = %v %v", text, withLink, ok)
		}
	}
	for _, arg := range []string{"true", "1", "yes", "y", "on", "link", "TRUE", "Yes"} {
		if withLink, ok := parseNPCommand("/np " + arg); !ok || !withLink {
			t.Fatalf("parse /np %s = %v %v", arg, withLink, ok)
		}
	}
	for _, arg := range []string{"false", "0", "no", "n", "off", "maybe"} {
		if withLink, ok := parseNPCommand("/np " + arg); !ok || withLink {
			t.Fatalf("parse /np %s = %v %v", arg, withLink, ok)
		}
	}
	for _, text := range []string{"", "np", "/npr", "/npfoo", "hello /np"} {
		if _, ok := parseNPCommand(text); ok {
			t.Fatalf("parse %q ok, want not-a-command", text)
		}
	}
	// "/np true extra" parses as /np with a non-truthy argument
	if withLink, ok := parseNPCommand("/np true extra"); !ok || withLink {
		t.Fatalf("parse extra = %v %v", withLink, ok)
	}
}

func playingData() map[string]any {
	return map[string]any{
		"ok": true, "is_playing": true, "stale": false,
		"track": map[string]any{
			"track_id":   "yin:soundcloud-non-album-tracks-02-hal-dll",
			"title":      "hal.dll",
			"artist":     "yung innanet",
			"listen_url": "/listen/yin:soundcloud-non-album-tracks-02-hal-dll/",
		},
	}
}

func TestFormatNP(t *testing.T) {
	if got := formatNP(playingData(), false); got != "♪ NP: hal.dll - yung innanet" {
		t.Fatalf("bare = %q", got)
	}
	want := "♪ NP: hal.dll - yung innanet | https://tunes.casuconsulto.click/listen/yin:soundcloud-non-album-tracks-02-hal-dll/"
	if got := formatNP(playingData(), true); got != want {
		t.Fatalf("link = %q", got)
	}

	data := playingData()
	data["track"].(map[string]any)["short_url"] = "/listen/9f2c1a7e-0000-5000-8000-000000000000/"
	want = "♪ NP: hal.dll - yung innanet | https://tunes.casuconsulto.click/listen/9f2c1a7e-0000-5000-8000-000000000000/"
	if got := formatNP(data, true); got != want {
		t.Fatalf("short_url = %q", got)
	}

	data = playingData()
	data["track"].(map[string]any)["short_url"] = nil
	if got := formatNP(data, true); got == "" || got == want {
		t.Fatalf("short_url null fallback = %q", got)
	}

	data = playingData()
	data["track"].(map[string]any)["listen_url"] = "https://tunes.casuconsulto.click/listen/abc/"
	if got := formatNP(data, true); got != "♪ NP: hal.dll - yung innanet | https://tunes.casuconsulto.click/listen/abc/" {
		t.Fatalf("absolute = %q", got)
	}

	data = playingData()
	data["track"].(map[string]any)["artist"] = ""
	if got := formatNP(data, false); got != "♪ NP: hal.dll" {
		t.Fatalf("no artist = %q", got)
	}

	data = playingData()
	data["track"].(map[string]any)["listen_url"] = nil
	if got := formatNP(data, true); got != "♪ NP: hal.dll - yung innanet" {
		t.Fatalf("no link = %q", got)
	}

	silent := []map[string]any{
		nil,
		{},
		{"is_playing": false, "track": playingData()["track"]},
		{"is_playing": true, "stale": true, "track": playingData()["track"]},
		{"is_playing": true, "stale": false, "track": nil},
		{"is_playing": true, "stale": false, "track": map[string]any{"title": ""}},
	}
	for i, data := range silent {
		if got := formatNP(data, false); got != "" {
			t.Fatalf("silent %d = %q", i, got)
		}
	}
}

func TestNPCommandConsumedAndAcked(t *testing.T) {
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	d := New(Options{
		Config: testConfig(t.TempDir()), API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
		NowPlayingFetch: func() (map[string]any, error) {
			return playingData(), nil
		},
	})
	fake := &fakeIRC{}
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: fake.send, Delay: time.Millisecond,
		OnAck: d.handleAck, OnEcho: d.handleOutboundEcho,
		Logf: func(string, ...any) {},
	})
	outboxAPI.outboxOnce = true
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "np-1", Channel: "#test_chan", Text: "/np", Kind: "message"},
	}
	d.connectedFn = func() bool { return true }
	d.sendQueue.Start()
	defer d.sendQueue.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.outboxLoop(ctx)

	waitUntil(t, "np line sent + acked", func() bool {
		api.mu.Lock()
		acks := len(api.acks)
		api.mu.Unlock()
		return acks >= 1 && len(fake.all()) >= 1
	})
	lines := fake.all()
	if len(lines) != 1 || lines[0] != "PRIVMSG #test_chan :♪ NP: hal.dll - yung innanet" {
		t.Fatalf("sent = %q", lines)
	}
}

func TestNPCommandSilentWhenNothingPlaying(t *testing.T) {
	api, outboxAPI := newFakeAPI(), newFakeAPI()
	d := New(Options{
		Config: testConfig(t.TempDir()), API: api, OutboxAPI: outboxAPI,
		Logf: func(string, ...any) {},
		NowPlayingFetch: func() (map[string]any, error) {
			return map[string]any{"is_playing": false}, nil
		},
	})
	fake := &fakeIRC{}
	d.sendQueue = sendqueue.New(sendqueue.Options{
		Send: fake.send, Delay: time.Millisecond,
		OnAck: d.handleAck, OnEcho: d.handleOutboundEcho,
		Logf: func(string, ...any) {},
	})
	outboxAPI.outboxOnce = true
	outboxAPI.outbox = []apiclient.OutboxItem{
		{ID: "np-1", Channel: "#test_chan", Text: "/np true", Kind: "privmsg"},
	}
	d.connectedFn = func() bool { return true }
	d.sendQueue.Start()
	defer d.sendQueue.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.outboxLoop(ctx)

	waitUntil(t, "np acked", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return len(api.acks) >= 1
	})
	time.Sleep(50 * time.Millisecond)
	if len(fake.all()) != 0 {
		t.Fatalf("sent while silent: %q", fake.all())
	}
}
