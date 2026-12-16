package complete

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Model is the completion model leg. prompt in, raw completion
// text out; errors/timeouts are the caller's empty-completion
// path, never surfaced to typing.
type Model interface {
	Complete(ctx context.Context, user, prompt string) (string, error)
}

// HarnessModel calls 343-harness's openai-shaped surface with an
// explicit local model. route (dec 16 2026): daemon on the ec2
// api host -> https://cloud.casuconsulto.click/harness (cloud
// caddy leg, source-ip locked to the api host, handle_path ->
// harness loopback 127.0.0.1:8085 on cloudzy) -> lenovo ollama
// over tailnet. the daemon never goes through the public
// /harness relay route (its 6/min deck caps are for casu-deck,
// not typing) and never exposes the harness itself.
// harnessHTTPTimeout: hang backstop only, above the 6s reply cap.
const harnessHTTPTimeout = 15 * time.Second

type HarnessModel struct {
	BaseURL   string // e.g. https://cloud.casuconsulto.click/harness
	ModelName string // explicit, e.g. lfm2:latest
	HTTP      *http.Client
}

// Complete is the ghost budget: 16 tokens, one short continuation.
func (m *HarnessModel) Complete(ctx context.Context, user, prompt string) (string, error) {
	return m.CompleteTokens(ctx, user, prompt, 16)
}

// CompleteTokens is Complete with an explicit token budget
// (slice-2 whole reply: 64). stop stays newline either way —
// one irc line is the unit.
func (m *HarnessModel) CompleteTokens(ctx context.Context, user, prompt string, maxTokens int) (string, error) {
	if maxTokens <= 0 {
		maxTokens = 16
	}
	// never cloud: provider-namespaced ids (openrouter/...) are
	// refused here even if config points at one. local ollama
	// ids are name:tag.
	if m.ModelName == "" || strings.Contains(m.ModelName, "/") {
		return "", fmt.Errorf("complete: refusing non-local model %q", m.ModelName)
	}
	body, err := json.Marshal(map[string]any{
		"model": m.ModelName,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
		"max_tokens":  maxTokens,
		"stop":        []string{"\n"},
		"temperature": 0.2,
		"stream":      false,
	})
	if err != nil {
		return "", err
	}
	url := strings.TrimRight(m.BaseURL, "/") + "/v1/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Harness-Client", "bownser-complete")
	req.Header.Set("X-Harness-User", user)
	client := m.HTTP
	if client == nil {
		// the caller's context is the real cap (inline ~2s live,
		// reply 6s); the client timeout is only a hang backstop
		// and must sit above both — at 5s it silently ate the
		// reply cap's last second (measured live dec 16: two
		// empties at exactly ~5005ms).
		client = &http.Client{Timeout: harnessHTTPTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("complete: harness status %d", resp.StatusCode)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("complete: harness returned no choices")
	}
	return parsed.Choices[0].Message.Content, nil
}

// BuildPrompt: few-shot from retrieved own messages + the prefix.
// one user message, output-only-the-continuation contract; the
// trim gate downstream handles a chatty small model.
func BuildPrompt(prefix string, hits []Hit) string {
	var b strings.Builder
	b.WriteString("autocomplete this person's chat message in their voice. examples they sent:\n")
	for _, h := range hits {
		b.WriteString("- ")
		b.WriteString(h.Text)
		b.WriteByte('\n')
	}
	b.WriteString("\noutput only the next words of the partial message, no quotes or explanation.\n")
	b.WriteString("partial: ")
	b.WriteString(prefix)
	b.WriteString("\ncontinuation:")
	return b.String()
}

// TrimCompletion is the confidence gate: a short completion, or
// one that agrees with retrieval (its text appears in a retrieved
// message), ships whole (rest-of-sentence); anything longer
// ships as first word only. also strips a model echoing the
// prefix, surrounding quotes, and everything past the first line.
func TrimCompletion(raw, prefix string, hits []Hit) string {
	s := raw
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	// echo strip: model repeated the partial message.
	if strings.HasPrefix(strings.ToLower(s), strings.ToLower(prefix)) && len(s) > len(prefix) {
		s = s[len(prefix):]
	}
	s = strings.Trim(s, "\"'`")
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	// preserve exactly one leading space when the prefix does not
	// end in whitespace and the model supplied one (word boundary
	// the typist hasn't typed yet); mid-word completions keep
	// none.
	lead := ""
	if !strings.HasSuffix(prefix, " ") && strings.HasPrefix(s, " ") {
		lead = " "
	}
	words := strings.Fields(trimmed)
	agree := false
	low := strings.ToLower(trimmed)
	for _, h := range hits {
		if strings.Contains(strings.ToLower(h.Text), low) {
			agree = true
			break
		}
	}
	if len(words) <= 4 || len(trimmed) <= 32 || agree {
		return lead + trimmed
	}
	return lead + words[0]
}
