package apiserver

// f23 archive proxy client: history/search/health against the
// python archive service (archive_service.py, 127.0.0.1:8014,
// sqlite/fts5). decision rationale in reads.go. the bearer
// token (ARCHIVE_TOKEN, same name the archive service uses)
// never leaves this process: upstream failures collapse to
// ErrArchiveUnavailable at the handler.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type archiveClient struct {
	base    string
	token   string
	resolve func(conversation string) (string, error)
	http    *http.Client
}

// NewArchiveClient builds the proxy. resolve maps an opaque
// conversation id to the archive's channel key (daemon-owned:
// namespace validation lives there, f27-additive). nil when
// token empty — unconfigured is a labeled 503, not a guess.
func NewArchiveClient(base, token string, resolve func(string) (string, error)) Archive {
	if token == "" || resolve == nil {
		return nil
	}
	if base == "" {
		base = "http://127.0.0.1:8014"
	}
	return &archiveClient{
		base:    strings.TrimRight(base, "/"),
		token:   token,
		resolve: resolve,
		http:    &http.Client{Timeout: 5 * time.Second},
	}
}

func (c *archiveClient) get(ctx context.Context, path string, params url.Values) (map[string]json.RawMessage, error) {
	u := c.base + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("archive request: %w", err)
	}
	defer resp.Body.Close()
	// bounded: a history page is <=200 rows, art_lines capped
	// upstream; 8MiB is generous headroom, not a flood surface.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("archive %s: status %d", path, resp.StatusCode)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("archive %s: bad json: %w", path, err)
	}
	return decoded, nil
}

func pageFrom(decoded map[string]json.RawMessage, key string) (Page, error) {
	var page Page
	if raw, ok := decoded[key]; ok {
		if err := json.Unmarshal(raw, &page.Messages); err != nil {
			return Page{}, fmt.Errorf("archive %s: %w", key, err)
		}
	}
	if raw, ok := decoded["has_more"]; ok {
		_ = json.Unmarshal(raw, &page.HasMore)
	}
	if page.Messages == nil {
		page.Messages = []json.RawMessage{}
	}
	return page, nil
}

func (c *archiveClient) History(ctx context.Context, conversation string, beforeTS float64, hasBefore bool, limit int) (Page, error) {
	channel, err := c.resolve(conversation)
	if err != nil {
		return Page{}, ErrUnknownConversation
	}
	params := url.Values{
		"channel": {channel},
		"limit":   {strconv.Itoa(limit)},
	}
	if hasBefore {
		params.Set("before_ts", strconv.FormatFloat(beforeTS, 'f', -1, 64))
	}
	decoded, err := c.get(ctx, "/archive/history", params)
	if err != nil {
		return Page{}, err
	}
	return pageFrom(decoded, "messages")
}

func (c *archiveClient) post(ctx context.Context, path string, payload any) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.base+path, strings.NewReader(string(raw)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("archive request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("archive %s: status %d", path, resp.StatusCode)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("archive %s: bad json: %w", path, err)
	}
	return decoded, nil
}

func (c *archiveClient) Search(ctx context.Context, pred SearchPredicate, conversation string, beforeTS float64, hasBefore bool, limit int) (Page, error) {
	channel := ""
	if conversation != "" {
		resolved, err := c.resolve(conversation)
		if err != nil {
			return Page{}, ErrUnknownConversation
		}
		channel = resolved
	}
	if pred.LegacyOnly() {
		// pre-predicate shape: keep GET so a daemon rollback
		// against an old archive service still searches.
		params := url.Values{
			"q":     {pred.Q},
			"limit": {strconv.Itoa(limit)},
		}
		if channel != "" {
			params.Set("channel", channel)
		}
		if hasBefore {
			params.Set("before_ts", strconv.FormatFloat(beforeTS, 'f', -1, 64))
		}
		decoded, err := c.get(ctx, "/archive/search", params)
		if err != nil {
			return Page{}, err
		}
		return pageFrom(decoded, "results")
	}
	payload := map[string]any{"predicate": pred, "limit": limit}
	if channel != "" {
		payload["channel"] = channel
	}
	if hasBefore {
		payload["before_ts"] = beforeTS
	}
	decoded, err := c.post(ctx, "/archive/search", payload)
	if err != nil {
		return Page{}, err
	}
	return pageFrom(decoded, "results")
}

func (c *archiveClient) Health(ctx context.Context) (map[string]any, error) {
	decoded, err := c.get(ctx, "/archive/health", nil)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for k, raw := range decoded {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			out[k] = v
		}
	}
	return out, nil
}
