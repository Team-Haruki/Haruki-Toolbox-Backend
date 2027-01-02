package tickettriage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	json "encoding/json/v2"
)

// What can go wrong between the backend and the model. A refused status is
// failProviderStatus followed by its number.
const (
	failProviderTimeout     failure = "provider_timeout"
	failProviderUnreachable failure = "provider_unreachable"
	failProviderStatus      failure = "provider_status_"
	failProviderFormat      failure = "provider_format"
	failProviderTooLarge    failure = "provider_too_large"
	failAnswerTruncated     failure = "answer_truncated"
)

const (
	// maxResponseBytes leaves room for a model that sends its reasoning along.
	maxResponseBytes = 256 << 10
	// retryPause is the wait before the second try, unless the service asks for
	// another one.
	retryPause = time.Second
)

// model is one language model behind an OpenAI compatible API.
type model struct {
	endpoint   string
	apiKey     *string
	name       string
	jsonObject bool
	parameters map[string]any
	timeout    time.Duration // of one request
	pause      time.Duration
	client     *http.Client
}

func newModel(cfg Config) *model {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Tickets go to the configured service and to nobody in between.
	transport.Proxy = nil
	transport.MaxResponseHeaderBytes = 64 << 10
	return &model{
		endpoint:   cfg.baseURL + "/chat/completions",
		apiKey:     cfg.apiKey,
		name:       cfg.model,
		jsonObject: cfg.jsonObject,
		parameters: cfg.parameters,
		timeout:    cfg.timeout / 2,
		pause:      retryPause,
		client: &http.Client{
			Transport: transport,
			// A redirect would take the ticket and the key to another address.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// complete returns what the model answers to user. It asks a second time when the
// service is busy, fails or does not answer, if ctx leaves the time.
func (m *model) complete(ctx context.Context, system, user string) (string, usage, error) {
	body, err := json.Marshal(m.request(system, user))
	if err != nil {
		return "", usage{}, err
	}
	content, used, wait, err := m.ask(ctx, body)
	if wait == 0 || !sleep(ctx, wait) {
		return content, used, err
	}
	content, used, _, err = m.ask(ctx, body)
	return content, used, err
}

// ownFields are set by request, and cannot be set in the configuration.
var ownFields = []string{"model", "messages", "response_format", "stream"}

func (m *model) request(system, user string) map[string]any {
	format := map[string]any{"type": "json_object"}
	if !m.jsonObject {
		format = map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "ticket_triage", "strict": true, "schema": answerSchema,
		}}
	}
	request := map[string]any{"temperature": 0}
	maps.Copy(request, m.parameters)
	request["model"] = m.name
	request["stream"] = false
	request["response_format"] = format
	request["messages"] = []map[string]string{
		{"role": "system", "content": system},
		{"role": "user", "content": user},
	}
	return request
}

// ask makes one request. wait is not zero when another one may have more luck.
func (m *model) ask(ctx context.Context, body []byte) (content string, used usage, wait time.Duration, err error) {
	asking, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(asking, http.MethodPost, m.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", usage{}, 0, failProviderUnreachable
	}
	request.Header.Set("Authorization", "Bearer "+*m.apiKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := m.client.Do(request)
	if err != nil {
		return "", usage{}, m.pause, connectionFailure(ctx, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		// The body is left out on purpose: it may repeat the ticket or the key.
		err := failProviderStatus + failure(strconv.Itoa(response.StatusCode))
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= http.StatusInternalServerError {
			return "", usage{}, retryAfter(response.Header, m.pause), err
		}
		return "", usage{}, 0, err
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return "", usage{}, m.pause, connectionFailure(ctx, err)
	}
	if len(raw) > maxResponseBytes {
		return "", usage{}, 0, failProviderTooLarge
	}
	content, used, err = parseCompletion(raw)
	return content, used, 0, err
}

func parseCompletion(raw []byte) (string, usage, error) {
	var completion struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage usage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil || len(completion.Choices) != 1 {
		return "", usage{}, failProviderFormat
	}
	used := usage{PromptTokens: max(completion.Usage.PromptTokens, 0), CompletionTokens: max(completion.Usage.CompletionTokens, 0)}
	if completion.Choices[0].FinishReason == "length" {
		return "", used, failAnswerTruncated
	}
	return completion.Choices[0].Message.Content, used, nil
}

// connectionFailure keeps the end of ctx, which is not a failure of the service
// when it is the shutdown. The error itself stays here, for it has the address of
// the service.
func connectionFailure(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return failProviderTimeout
	}
	return failProviderUnreachable
}

// retryAfter returns the seconds that the service asks to wait. An hour is as
// good as never.
func retryAfter(header http.Header, fallback time.Duration) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header.Get("Retry-After")))
	if err != nil || seconds <= 0 {
		return fallback
	}
	return time.Duration(min(seconds, 3600)) * time.Second
}

// sleep reports whether ctx still has time left after wait. It does not begin to
// wait for nothing.
func sleep(ctx context.Context, wait time.Duration) bool {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
