package aicommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// status polling (python constants): every 1s while a chain is
// active (working / waiting-on-needs) -- polling only happens
// during an /ai, so a tight cadence costs nothing idle. fetch
// errors back off exponentially (2s, 4s, ... capped 30s); a
// successful fetch resets to 1s. the wait outlasts a legit
// chain: the server chain deadline defaults to 3600s, so the
// daemon waits 3900s -- long enough for the server to declare
// the chain failed (stall named) before the daemon gives up.
const (
	PollInterval        = 1 * time.Second
	PollErrorBackoffCap = 30 * time.Second
	PollTimeout         = 3900 * time.Second
	PollMaxErrors       = 3

	submitTimeout      = 30 * time.Second
	statusFetchTimeout = 15 * time.Second
)

// Client submits /ai jobs to bidipoqo and polls them settled.
// the token is the machine bearer for POST {base}/submit-machine
// and GET {base}/status; it is never logged.
type Client struct {
	Base       string
	Token      string
	HTTPClient *http.Client
	Logf       func(format string, args ...any)

	pollInterval time.Duration
	pollTimeout  time.Duration
	maxErrors    int

	// test seams, mirroring python's fetch/sleep/monotonic params
	fetch     func(ctx context.Context, jobID string) (map[string]any, string)
	sleep     func(ctx context.Context, d time.Duration) error
	monotonic func() float64
}

func New(base, token string, logf func(format string, args ...any)) *Client {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Client{
		Base:         strings.TrimRight(base, "/"),
		Token:        token,
		HTTPClient:   &http.Client{},
		Logf:         logf,
		pollInterval: PollInterval,
		pollTimeout:  PollTimeout,
		maxErrors:    PollMaxErrors,
		sleep: func(ctx context.Context, d time.Duration) error {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
		monotonic: func() float64 {
			return float64(time.Now().UnixNano()) / 1e9
		},
	}
}

// pyTruthy is python truthiness for json values (ok fields).
func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// pyStrOrEmpty is str(payload.get(k) or ""): falsy reads empty,
// non-strings stringify (and then match nothing known).
func pyStrOrEmpty(v any) string {
	if !pyTruthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Submit is submit_ai_task + _sync_submit: POST
// {base}/submit-machine, retry once on a network error only,
// never on an http error response (the server may already have
// the job). error text is python's, since the daemon posts it
// in-channel; the one divergence is the wrapped network/json
// error wording, which is go's, not urllib's.
func (c *Client) Submit(ctx context.Context, channel, prompt string) (string, error) {
	if c.Token == "" {
		return "", errors.New("BIDIPOQO_SUBMIT_TOKEN is not configured")
	}
	body, err := json.Marshal(map[string]any{
		"text":   BuildPayload(channel, prompt),
		"origin": Origin,
		"chain":  map[string]any{"turn_cap": ChainTurnCap},
	})
	if err != nil {
		return "", err
	}
	for attempt := 1; attempt <= 2; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, submitTimeout)
		req, err := http.NewRequestWithContext(reqCtx, "POST",
			c.Base+"/submit-machine", bytes.NewReader(body))
		if err != nil {
			cancel()
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "irc-bouncer-daemon/1.0")
		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if attempt == 1 {
				continue // retry once on a network error only
			}
			return "", fmt.Errorf(
				"bidipoqo submit failed: network error: %w", err)
		}
		raw, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if resp.StatusCode >= 400 {
			detail := truncateRunes(string(raw), 300)
			return "", errors.New(strings.TrimSpace(fmt.Sprintf(
				"bidipoqo submit failed: HTTP %d %s",
				resp.StatusCode, detail)))
		}
		if readErr != nil {
			return "", readErr
		}
		var data any
		if err := json.Unmarshal(raw, &data); err != nil {
			// python lets this propagate to the daemon's generic
			// submit-failure wrap; same here
			return "", err
		}
		m, ok := data.(map[string]any)
		if !ok || !pyTruthy(m["ok"]) || !pyTruthy(m["id"]) {
			return "", fmt.Errorf(
				"bidipoqo submit failed: unexpected response: %s",
				truncateRunes(string(raw), 300))
		}
		return pyStrOrEmpty(m["id"]), nil
	}
	return "", errors.New("bidipoqo submit failed: unknown error")
}

// fetchStatus is _sync_fetch_status: GET {base}/status?id=<job>.
// returns (payload, errorText); exactly one is set.
func (c *Client) fetchStatus(ctx context.Context, jobID string) (map[string]any, string) {
	reqCtx, cancel := context.WithTimeout(ctx, statusFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, "GET",
		c.Base+"/status?id="+url.QueryEscape(jobID), nil)
	if err != nil {
		return nil, fmt.Sprintf("network error: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("User-Agent", "irc-bouncer-daemon/1.0")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Sprintf("network error: %v", err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		detail := truncateRunes(string(raw), 200)
		return nil, strings.TrimSpace(fmt.Sprintf(
			"HTTP %d %s", resp.StatusCode, detail))
	}
	if readErr != nil {
		return nil, fmt.Sprintf("network error: %v", readErr)
	}
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Sprintf("unreadable status response: %v", err)
	}
	m, ok := data.(map[string]any)
	if !ok || !pyTruthy(m["ok"]) {
		return nil, fmt.Sprintf("unexpected status response: %s",
			truncateRunes(string(raw), 200))
	}
	return m, ""
}

// Poll is poll_ai_answer: poll until the chain settles, return
// the text to post (answer, or a failure line naming the stall).
// keys off chain_state: working / waiting-on-needs keep polling
// and post nothing -- an intermediate needs turn is never
// terminal. a payload without chain_state falls back to the
// legacy status, needs still never terminal. the only error
// return is ctx cancellation (shutdown mid-chain: python's
// CancelledError, nothing posted).
func (c *Client) Poll(ctx context.Context, jobID string) (string, error) {
	if c.Token == "" {
		return "couldn't check on that task: " +
			"BIDIPOQO_SUBMIT_TOKEN is not configured", nil
	}
	fetch := c.fetch
	if fetch == nil {
		fetch = c.fetchStatus
	}
	deadline := c.monotonic() + c.pollTimeout.Seconds()
	consecutiveErrors := 0
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		payload, errText := fetch(ctx, jobID)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if errText != "" || payload == nil {
			consecutiveErrors++
			c.Logf("ai: status poll for %s failed (%d/%d): %s",
				jobID, consecutiveErrors, c.maxErrors, errText)
			if consecutiveErrors >= c.maxErrors {
				return fmt.Sprintf(
					"couldn't check on that task (status poll failed: %s)",
					errText), nil
			}
		} else {
			consecutiveErrors = 0
			switch chainState := pyStrOrEmpty(payload["chain_state"]); chainState {
			case "done":
				if answer, ok := ExtractAnswer(payload); ok {
					return answer, nil
				}
				return "that task finished but came back with no answer", nil
			case "failed":
				return failureText(payload), nil
			case "working", "waiting-on-needs":
				// chain still moving; post nothing, keep polling
			case "":
				// legacy fallback (no chain_state)
				switch pyStrOrEmpty(payload["status"]) {
				case "ok":
					if answer, ok := ExtractAnswer(payload); ok {
						return answer, nil
					}
					return "that task finished but came back with no answer", nil
				case "pending", "needs":
					// keep polling; needs is never terminal
				default:
					return failureText(payload), nil
				}
			default:
				c.Logf("ai: unknown chain_state %q for %s, still polling",
					chainState, jobID)
			}
		}
		remaining := deadline - c.monotonic()
		if remaining <= 0 {
			minutes := max(1, int(math.RoundToEven(
				c.pollTimeout.Seconds()/60)))
			return fmt.Sprintf("timed out waiting for an answer "+
				"(%d minutes), giving up on that one", minutes), nil
		}
		delay := c.pollInterval
		if consecutiveErrors > 0 {
			delay = min(
				c.pollInterval<<consecutiveErrors,
				PollErrorBackoffCap)
		}
		if err := c.sleep(ctx, min(delay,
			time.Duration(remaining*float64(time.Second)))); err != nil {
			return "", err
		}
	}
}
