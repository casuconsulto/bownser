package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// /np now-playing, ported from bouncer/now_playing.py: intercepted
// in the outbox loop, never sent as chat; silence when nothing is
// playing or the endpoint can't be reached.

const nowPlayingURL = "https://tunes.casuconsulto.click/api/player/now"
const tunesBase = "https://tunes.casuconsulto.click"

var npRe = regexp.MustCompile(`(?i)^/np(?:\s+(.+))?$`)

var npTruthy = map[string]bool{
	"true": true, "1": true, "yes": true, "y": true, "on": true, "link": true,
}

// parseNPCommand: (withLink, isCommand). mirrors parse_np_command's
// True/False/None.
func parseNPCommand(text string) (bool, bool) {
	if text == "" {
		return false, false
	}
	m := npRe.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return false, false
	}
	arg := strings.ToLower(strings.TrimSpace(m[1]))
	if arg == "" {
		return false, true
	}
	return npTruthy[arg], true
}

func npString(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// formatNP mirrors format_np; "" means send nothing.
func formatNP(data map[string]any, withLink bool) string {
	if data == nil {
		return ""
	}
	if playing, _ := data["is_playing"].(bool); !playing {
		return ""
	}
	if stale, _ := data["stale"].(bool); stale {
		return ""
	}
	track, ok := data["track"].(map[string]any)
	if !ok {
		return ""
	}
	title := npString(track["title"])
	if title == "" {
		return ""
	}
	line := "♪ NP: " + title
	if artist := npString(track["artist"]); artist != "" {
		line += " - " + artist
	}
	if withLink {
		link := npString(track["short_url"])
		if link == "" {
			link = npString(track["listen_url"])
		}
		if link != "" {
			if strings.HasPrefix(link, "/") {
				link = tunesBase + link
			}
			line += " | " + link
		}
	}
	return line
}

// fetchNowPlaying mirrors fetch_now_playing: any failure is nil
// data, meaning silence.
func fetchNowPlaying() (map[string]any, error) {
	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest("GET", nowPlayingURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "irc-bouncer-daemon/1.0")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("now-playing HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	return data, nil
}
