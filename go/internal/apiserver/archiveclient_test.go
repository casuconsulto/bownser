package apiserver

// f23 archive proxy client against a fake archive service:
// bearer presented upstream, channel resolved from conversation
// id, rows pass through raw, failures generic.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestArchiveClientProxy(t *testing.T) {
	var gotAuth, gotQuery, gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotQuery, gotPath = r.Header.Get("Authorization"), r.URL.RawQuery, r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/archive/history":
			fmt.Fprint(w, `{"ok":true,"messages":[{"id":"a","ts":10,"art_lines":["x"]}],"has_more":false}`)
		case "/archive/search":
			fmt.Fprint(w, `{"ok":true,"results":[{"id":"b","ts":20}],"has_more":true}`)
		case "/archive/health":
			fmt.Fprint(w, `{"ok":true,"count":7,"fts5":true}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer up.Close()
	resolve := func(conv string) (string, error) {
		if strings.HasPrefix(conv, "irc:irc.example:") {
			return strings.TrimPrefix(conv, "irc:irc.example:"), nil
		}
		return "", errors.New("nope")
	}
	client := NewArchiveClient(up.URL, "archive-tok", resolve)
	page, err := client.History(context.Background(), "irc:irc.example:#tcpdirect", 99.5, true, 2)
	if err != nil || len(page.Messages) != 1 || page.HasMore {
		t.Fatalf("history page=%+v err=%v", page, err)
	}
	if gotAuth != "Bearer archive-tok" || gotPath != "/archive/history" ||
		!strings.Contains(gotQuery, "channel=%23tcpdirect") ||
		!strings.Contains(gotQuery, "before_ts=99.5") ||
		!strings.Contains(gotQuery, "limit=2") {
		t.Fatalf("upstream auth=%q path=%q query=%q", gotAuth, gotPath, gotQuery)
	}
	if !strings.Contains(string(page.Messages[0]), "art_lines") {
		t.Fatalf("raw row lost art_lines: %s", page.Messages[0])
	}
	page, err = client.Search(context.Background(), SearchPredicate{Q: "banana"}, "", 0, false, 50)
	if err != nil || !page.HasMore || strings.Contains(gotQuery, "channel=") {
		t.Fatalf("search page=%+v err=%v query=%q", page, err, gotQuery)
	}
	if _, err := client.History(context.Background(), "irc:other:#x", 0, false, 1); !errors.Is(err, ErrUnknownConversation) {
		t.Fatalf("unknown conversation err=%v", err)
	}
	health, err := client.Health(context.Background())
	if err != nil || health["count"] != float64(7) {
		t.Fatalf("health %v err=%v", health, err)
	}
	if NewArchiveClient(up.URL, "", resolve) != nil {
		t.Fatal("empty token must yield nil (unconfigured)")
	}
}
