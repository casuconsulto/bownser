// f8 /ai submit + poll, translated from tests/test_ai_command.py
// (TestSubmit, TestPollAiAnswer). httptest + scripted fakes only;
// no real bidipoqo jobs.
package aicommand

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSubmitSuccessPostsBearerJSON(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotAuth, gotUA, gotCT string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotUA = r.Header.Get("User-Agent")
			gotCT = r.Header.Get("Content-Type")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			_, _ = w.Write([]byte(`{"ok":true,"id":"bp-test-1"}`))
		}))
	defer srv.Close()

	c := New(srv.URL+"/bidipoqo/api/bidipoqo/", "sekrit", nil)
	jobID, err := c.Submit(context.Background(), "#chan", "do a thing")
	if err != nil || jobID != "bp-test-1" {
		t.Fatalf("Submit = %q, %v", jobID, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/bidipoqo/api/bidipoqo/submit-machine" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer sekrit" || gotUA != "irc-bouncer-daemon/1.0" ||
		gotCT != "application/json" {
		t.Fatalf("headers auth=%q ua=%q ct=%q", gotAuth, gotUA, gotCT)
	}
	text, _ := body["text"].(string)
	if !strings.Contains(text, "do a thing") ||
		strings.Contains(text, "bouncer_send") ||
		strings.Contains(text, "details.answer") {
		t.Fatalf("text = %q", text)
	}
	if body["origin"] != "hardchats" {
		t.Fatalf("origin = %v", body["origin"])
	}
	chain, _ := body["chain"].(map[string]any)
	if chain["turn_cap"] != float64(3) {
		t.Fatalf("chain = %v", body["chain"])
	}
}

func TestSubmitNoTokenNoHTTP(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	c := New(srv.URL, "", nil)
	jobID, err := c.Submit(context.Background(), "#chan", "do a thing")
	if jobID != "" || err == nil ||
		!strings.Contains(err.Error(), "BIDIPOQO_SUBMIT_TOKEN") {
		t.Fatalf("Submit = %q, %v", jobID, err)
	}
	if hits != 0 {
		t.Fatalf("http hits = %d, want 0", hits)
	}
}

func TestSubmitHTTPErrorNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(401)
			_, _ = w.Write([]byte("nope"))
		}))
	defer srv.Close()
	c := New(srv.URL, "sekrit", nil)
	jobID, err := c.Submit(context.Background(), "#chan", "do a thing")
	if jobID != "" || err == nil ||
		!strings.Contains(err.Error(), "HTTP 401") ||
		!strings.Contains(err.Error(), "nope") {
		t.Fatalf("Submit = %q, %v", jobID, err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (http errors never retry)", calls)
	}
}

func TestSubmitNetworkErrorRetriedOnce(t *testing.T) {
	calls := 0
	c := New("https://api.example", "sekrit", nil)
	c.HTTPClient = &http.Client{Transport: roundTripFunc(
		func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("boom")
			}
			return &http.Response{
				StatusCode: 200,
				Body: io.NopCloser(strings.NewReader(
					`{"ok":true,"id":"bp-test-2"}`)),
				Header: make(http.Header),
			}, nil
		})}
	jobID, err := c.Submit(context.Background(), "#chan", "do a thing")
	if err != nil || jobID != "bp-test-2" || calls != 2 {
		t.Fatalf("Submit = %q, %v, calls %d", jobID, err, calls)
	}

	// both attempts network-fail: failure text, exactly 2 calls
	calls = 0
	c.HTTPClient.Transport = roundTripFunc(
		func(r *http.Request) (*http.Response, error) {
			calls++
			return nil, errors.New("boom")
		})
	jobID, err = c.Submit(context.Background(), "#chan", "do a thing")
	if jobID != "" || err == nil ||
		!strings.HasPrefix(err.Error(),
			"bidipoqo submit failed: network error:") || calls != 2 {
		t.Fatalf("Submit = %q, %v, calls %d", jobID, err, calls)
	}
}

func TestSubmitUnexpectedResponse(t *testing.T) {
	for _, respBody := range []string{
		`{"ok":false}`, `{"ok":true}`, `["not","a","dict"]`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(respBody))
			}))
		c := New(srv.URL, "sekrit", nil)
		jobID, err := c.Submit(context.Background(), "#chan", "x")
		srv.Close()
		if jobID != "" || err == nil ||
			!strings.Contains(err.Error(), "unexpected response") {
			t.Fatalf("body %s: Submit = %q, %v", respBody, jobID, err)
		}
	}
	// python: invalid json on submit is uncaught in _sync_submit
	// and surfaces via the daemon's generic submit-failure wrap;
	// here it is simply an error, never a job id, never retried
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = w.Write([]byte("not json"))
		}))
	defer srv.Close()
	c := New(srv.URL, "sekrit", nil)
	if jobID, err := c.Submit(context.Background(), "#chan", "x"); err == nil ||
		jobID != "" || calls != 1 {
		t.Fatalf("invalid json: %q, %v, calls %d", jobID, err, calls)
	}
}

// scriptedFetch returns (payload, errText) pairs in order, last
// one repeating, like the python _scripted_fetch.
type fetchResult struct {
	payload map[string]any
	errText string
}

func scriptedClient(script []fetchResult) (*Client, *int, *[]time.Duration) {
	c := New("https://api.example", "sekrit", nil)
	calls := 0
	var sleeps []time.Duration
	items := append([]fetchResult(nil), script...)
	c.fetch = func(ctx context.Context, jobID string) (map[string]any, string) {
		calls++
		if len(items) > 1 {
			r := items[0]
			items = items[1:]
			return r.payload, r.errText
		}
		return items[0].payload, items[0].errText
	}
	c.sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	return c, &calls, &sleeps
}

func poll(t *testing.T, c *Client) string {
	t.Helper()
	answer, err := c.Poll(context.Background(), "bp-1")
	if err != nil {
		t.Fatalf("Poll err = %v", err)
	}
	return answer
}

func TestPollWorkingThenDone(t *testing.T) {
	c, calls, sleeps := scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "status": "pending",
			"chain_state": "working", "answer": nil, "result": nil}, ""},
		{map[string]any{"ok": true, "status": "pending",
			"chain_state": "working", "answer": nil, "result": nil}, ""},
		{map[string]any{"ok": true, "status": "ok", "chain_state": "done",
			"answer": "answer text",
			"result": map[string]any{"status": "ok",
				"summary": "summary text",
				"details": map[string]any{
					"answer": "answer text", "done": true}}}, ""},
	})
	c.pollInterval = 5 * time.Second
	if answer := poll(t, c); answer != "answer text" {
		t.Fatalf("answer = %q", answer)
	}
	if *calls != 3 {
		t.Fatalf("calls = %d", *calls)
	}
	if len(*sleeps) != 2 || (*sleeps)[0] != 5*time.Second ||
		(*sleeps)[1] != 5*time.Second {
		t.Fatalf("sleeps = %v", *sleeps)
	}
}

func TestPollDoneLegacyFallbackAndNoAnswer(t *testing.T) {
	c, _, _ := scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "status": "ok", "chain_state": "done",
			"answer": nil,
			"result": map[string]any{"summary": "only summary"}}, ""},
	})
	if answer := poll(t, c); answer != "only summary" {
		t.Fatalf("answer = %q", answer)
	}
	c, _, _ = scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "status": "ok", "chain_state": "done",
			"answer": nil,
			"result": map[string]any{"status": "ok"}}, ""},
	})
	if answer := poll(t, c); !strings.Contains(answer, "no answer") {
		t.Fatalf("answer = %q", answer)
	}
}

func TestPollFailedChainSurfacesError(t *testing.T) {
	c, calls, _ := scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "status": "error",
			"chain_state": "failed", "answer": nil,
			"error": "chain stalled: turn cap 3 reached with needs outstanding",
			"result": map[string]any{"status": "ok",
				"summary": "needs delivery",
				"details": map[string]any{"done": false}}}, ""},
	})
	answer := poll(t, c)
	if !strings.Contains(answer, "couldn't do that one") ||
		!strings.Contains(answer, "turn cap 3") || *calls != 1 {
		t.Fatalf("answer = %q calls %d", answer, *calls)
	}
}

func TestPollWaitingOnNeedsKeepsPolling(t *testing.T) {
	c, calls, _ := scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "status": "pending",
			"chain_state": "working", "answer": nil, "result": nil}, ""},
		{map[string]any{"ok": true, "status": "needs",
			"chain_state": "waiting-on-needs", "answer": nil,
			"result": map[string]any{"status": "ok",
				"summary": "needs delivery",
				"details": map[string]any{"done": false}}}, ""},
		{map[string]any{"ok": true, "status": "needs",
			"chain_state": "working", "answer": nil, "result": nil}, ""},
		{map[string]any{"ok": true, "status": "ok", "chain_state": "done",
			"answer": "sent and verified",
			"result": map[string]any{"status": "ok", "summary": "done",
				"details": map[string]any{"done": true,
					"answer": "sent and verified"}}}, ""},
	})
	if answer := poll(t, c); answer != "sent and verified" || *calls != 4 {
		t.Fatalf("answer = %q calls %d", answer, *calls)
	}
}

func TestPollLegacyStatusWithoutChainState(t *testing.T) {
	c, calls, _ := scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "status": "needs",
			"result": map[string]any{
				"details": map[string]any{"done": false}}}, ""},
		{map[string]any{"ok": true, "status": "ok",
			"result": map[string]any{
				"details": map[string]any{"answer": "legacy answer"}}}, ""},
	})
	if answer := poll(t, c); answer != "legacy answer" || *calls != 2 {
		t.Fatalf("answer = %q calls %d", answer, *calls)
	}
	// legacy non-pending/needs/ok settles as failure
	c, _, _ = scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "status": "error",
			"error": "worker exploded"}, ""},
	})
	if answer := poll(t, c); !strings.Contains(answer, "worker exploded") {
		t.Fatalf("answer = %q", answer)
	}
	// unknown chain_state: log and keep polling, never settle
	c, calls, _ = scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "chain_state": "frobnicking"}, ""},
		{map[string]any{"ok": true, "chain_state": "done",
			"answer": "eventually"}, ""},
	})
	if answer := poll(t, c); answer != "eventually" || *calls != 2 {
		t.Fatalf("answer = %q calls %d", answer, *calls)
	}
}

func TestPollHTTPFailuresThenFailureText(t *testing.T) {
	c, calls, _ := scriptedClient([]fetchResult{
		{nil, "HTTP 502 bad gateway"},
	})
	c.maxErrors = 3
	answer := poll(t, c)
	if !strings.Contains(answer, "couldn't check on that task") ||
		!strings.Contains(answer, "HTTP 502") || *calls != 3 {
		t.Fatalf("answer = %q calls %d", answer, *calls)
	}
}

func TestPollActiveCadenceAndErrorBackoff(t *testing.T) {
	if PollInterval != time.Second {
		t.Fatalf("PollInterval = %v, want 1s", PollInterval)
	}
	if PollTimeout != 3900*time.Second || PollMaxErrors != 3 ||
		PollErrorBackoffCap != 30*time.Second {
		t.Fatalf("poll constants drifted: %v %d %v",
			PollTimeout, PollMaxErrors, PollErrorBackoffCap)
	}
	c, _, sleeps := scriptedClient([]fetchResult{
		{nil, "network error: boom"},
		{nil, "network error: boom"},
		{map[string]any{"ok": true, "status": "pending",
			"chain_state": "working", "answer": nil}, ""},
		{map[string]any{"ok": true, "status": "ok",
			"chain_state": "done", "answer": "fast",
			"result": map[string]any{
				"details": map[string]any{"answer": "fast"}}}, ""},
	})
	c.maxErrors = 5
	if answer := poll(t, c); answer != "fast" {
		t.Fatalf("answer = %q", answer)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, time.Second}
	if len(*sleeps) != len(want) {
		t.Fatalf("sleeps = %v want %v", *sleeps, want)
	}
	for i := range want {
		if (*sleeps)[i] != want[i] {
			t.Fatalf("sleeps = %v want %v", *sleeps, want)
		}
	}
}

func TestPollTransientFailureRecovers(t *testing.T) {
	c, _, _ := scriptedClient([]fetchResult{
		{nil, "network error: boom"},
		{map[string]any{"ok": true, "status": "ok",
			"chain_state": "done", "answer": "recovered",
			"result": map[string]any{
				"details": map[string]any{"answer": "recovered"}}}, ""},
	})
	if answer := poll(t, c); answer != "recovered" {
		t.Fatalf("answer = %q", answer)
	}
}

func TestPollTimeoutIsFailureText(t *testing.T) {
	clock := 1000.0
	c, _, _ := scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "status": "pending",
			"chain_state": "working", "result": nil}, ""},
	})
	c.pollInterval = 5 * time.Second
	c.pollTimeout = 12 * time.Second
	c.monotonic = func() float64 { return clock }
	c.sleep = func(ctx context.Context, d time.Duration) error {
		clock += d.Seconds()
		return nil
	}
	if answer := poll(t, c); !strings.Contains(answer, "timed out") {
		t.Fatalf("answer = %q", answer)
	}
}

func TestPollNoToken(t *testing.T) {
	c := New("https://api.example", "", nil)
	answer, err := c.Poll(context.Background(), "bp-1")
	if err != nil || !strings.Contains(answer, "BIDIPOQO_SUBMIT_TOKEN") {
		t.Fatalf("Poll = %q, %v", answer, err)
	}
}

func TestPollCancelledMidWait(t *testing.T) {
	// shutdown mid-chain: python CancelledError propagates and
	// nothing is posted; go returns the ctx error the same way
	c, _, _ := scriptedClient([]fetchResult{
		{map[string]any{"ok": true, "chain_state": "working"}, ""},
	})
	ctx, cancel := context.WithCancel(context.Background())
	c.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}
	answer, err := c.Poll(ctx, "bp-1")
	if answer != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("Poll = %q, %v", answer, err)
	}
}

func TestStatusFetchBearerAndID(t *testing.T) {
	var gotURI, gotAuth, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			gotURI = r.URL.RequestURI()
			gotAuth = r.Header.Get("Authorization")
			gotMethod = r.Method
			_, _ = w.Write([]byte(`{"ok":true,` +
				`"id":"bp-20261212-011511-dac5e4","status":"ok",` +
				`"chain_state":"done","answer":"via http",` +
				`"result":{"details":{"answer":"via http"}}}`))
		}))
	defer srv.Close()
	c := New(srv.URL+"/bidipoqo/api/bidipoqo/", "sekrit", nil)
	answer, err := c.Poll(context.Background(), "bp-20261212-011511-dac5e4")
	if err != nil || answer != "via http" {
		t.Fatalf("Poll = %q, %v", answer, err)
	}
	if gotURI != "/bidipoqo/api/bidipoqo/status?id=bp-20261212-011511-dac5e4" ||
		gotAuth != "Bearer sekrit" || gotMethod != "GET" {
		t.Fatalf("uri=%q auth=%q method=%q", gotURI, gotAuth, gotMethod)
	}
}

func TestStatusFetchErrorsArePollErrors(t *testing.T) {
	// http error, unreadable body, and ok:false all count as
	// consecutive poll errors with python's error texts
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{502, "bad gateway", "HTTP 502 bad gateway"},
		{200, "not json", "unreadable status response"},
		{200, `{"ok":false}`, "unexpected status response"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
		c := New(srv.URL, "sekrit", nil)
		c.maxErrors = 1
		c.sleep = func(ctx context.Context, d time.Duration) error { return nil }
		answer, err := c.Poll(context.Background(), "bp-1")
		srv.Close()
		if err != nil || !strings.Contains(answer, tc.want) {
			t.Fatalf("status %d body %q: Poll = %q, %v (want %q)",
				tc.status, tc.body, answer, err, tc.want)
		}
	}
}
