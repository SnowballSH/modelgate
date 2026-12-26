package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/SnowballSH/modelgate/internal/oai"
	"github.com/SnowballSH/modelgate/internal/oairesp"
)

const (
	chatCompletionsPath = "/v1/chat/completions"
	responsesPath       = "/v1/responses"
)

type OpenAIClient struct {
	baseURL     string
	apiKey      string
	http        *http.Client
	sleep       func(time.Duration)
	idleTimeout time.Duration
	// reject logs a non-200 answer and turns it into the error to return.
	reject func(path string, status int, upstream upstreamError) error
}

func NewOpenAIClient(baseURL, apiKey string, httpClient *http.Client) *OpenAIClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &OpenAIClient{
		baseURL:     strings.TrimRight(baseURL, "/"),
		apiKey:      apiKey,
		http:        httpClient,
		sleep:       time.Sleep,
		idleTimeout: DefaultStreamIdleTimeout,
		reject:      rejectOpenAI,
	}
}

// SetStreamIdleTimeout replaces DefaultStreamIdleTimeout for this client's
// streamed calls; zero or less turns the idle abort off.
func (c *OpenAIClient) SetStreamIdleTimeout(timeout time.Duration) {
	c.idleTimeout = timeout
}

func (c *OpenAIClient) Chat(ctx context.Context, req oai.ChatRequest) (oai.ChatResponse, error) {
	req.Stream = false
	body, err := json.Marshal(req)
	if err != nil {
		return oai.ChatResponse{}, fmt.Errorf("%w: encode request", ErrUnavailable)
	}
	return postJSON[oai.ChatResponse](ctx, c, chatCompletionsPath, body)
}

func (c *OpenAIClient) Responses(ctx context.Context, req oairesp.Request) (oairesp.Response, error) {
	req.Stream = false
	body, err := json.Marshal(req)
	if err != nil {
		return oairesp.Response{}, fmt.Errorf("%w: encode request", ErrUnavailable)
	}
	return postJSON[oairesp.Response](ctx, c, responsesPath, body)
}

func postJSON[T any](ctx context.Context, c *OpenAIClient, path string, body []byte) (T, error) {
	var zero T
	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			c.sleep(backoff(attempt))
		}
		res, status, err := c.do(ctx, path, body)
		if err != nil {
			lastErr = err
			if retryable(err, status) {
				continue
			}
			return zero, err
		}
		var out T
		decodeErr := json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()
		if decodeErr != nil {
			return zero, fmt.Errorf("%w: decode response", ErrUnavailable)
		}
		return out, nil
	}
	return zero, lastErr
}

func (c *OpenAIClient) ChatStream(ctx context.Context, req oai.ChatRequest, each func(oai.ChatChunk) error) error {
	req.Stream = true
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("%w: encode request", ErrUnavailable)
	}
	return c.stream(func() (bool, int, error) {
		return c.chatStreamOnce(ctx, body, decodeChatChunk, each)
	})
}

func (c *OpenAIClient) ResponsesStream(ctx context.Context, req oairesp.Request, each func(oairesp.StreamEvent) error) error {
	req.Stream = true
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("%w: encode request", ErrUnavailable)
	}
	return c.stream(func() (bool, int, error) {
		return c.responsesStreamOnce(ctx, body, each)
	})
}

func (c *OpenAIClient) stream(once func() (bool, int, error)) error {
	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			c.sleep(backoff(attempt))
		}
		delivered, status, err := once()
		if err == nil {
			return nil
		}
		lastErr = err
		if delivered || !retryable(err, status) {
			return err
		}
	}
	return lastErr
}

var errMalformedChunk = fmt.Errorf("%w: malformed stream chunk", ErrUnavailable)

// chunkDecoder reads one stream payload. A payload that reports a failure
// returns its status and error, beside a chunk carrying any usage it reports.
type chunkDecoder func(payload []byte) (oai.ChatChunk, int, error)

func decodeChatChunk(payload []byte) (oai.ChatChunk, int, error) {
	var chunk oai.ChatChunk
	if json.Unmarshal(payload, &chunk) != nil {
		return oai.ChatChunk{}, http.StatusOK, errMalformedChunk
	}
	return chunk, http.StatusOK, nil
}

func (c *OpenAIClient) chatStreamOnce(ctx context.Context, body []byte, decode chunkDecoder, each func(oai.ChatChunk) error) (delivered bool, status int, err error) {
	ctx, guard := guardIdle(ctx, c.idleTimeout)
	defer guard.stop()
	res, status, err := c.do(ctx, chatCompletionsPath, body)
	if err != nil {
		return false, status, err
	}
	defer res.Body.Close()

	scanner := newSSEScanner(guard.reader(res.Body))
	for scanner.Scan() {
		payload, ok := dataPayload(scanner.Text())
		if !ok || payload == "" {
			continue
		}
		if payload == "[DONE]" {
			return delivered, status, nil
		}
		chunk, chunkStatus, chunkErr := decode([]byte(payload))
		if chunkErr != nil {
			if chunk.Usage != nil {
				delivered = true
				_ = each(chunk)
			}
			return delivered, chunkStatus, chunkErr
		}
		delivered = true
		if eachErr := each(chunk); eachErr != nil {
			return delivered, status, eachErr
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return delivered, status, mapTransportError(ctx, scanErr)
	}
	return delivered, status, fmt.Errorf("%w: stream ended before [DONE]", ErrUnavailable)
}

func (c *OpenAIClient) responsesStreamOnce(ctx context.Context, body []byte, each func(oairesp.StreamEvent) error) (delivered bool, status int, err error) {
	ctx, guard := guardIdle(ctx, c.idleTimeout)
	defer guard.stop()
	res, status, err := c.do(ctx, responsesPath, body)
	if err != nil {
		return false, status, err
	}
	defer res.Body.Close()

	scanner := newSSEScanner(guard.reader(res.Body))
	var name string
	for scanner.Scan() {
		line := scanner.Text()
		if event, ok := eventName(line); ok {
			name = event
			continue
		}
		payload, ok := dataPayload(line)
		if !ok || payload == "" {
			continue
		}
		var ev oairesp.StreamEvent
		if unmarshalErr := json.Unmarshal([]byte(payload), &ev); unmarshalErr != nil {
			return delivered, status, fmt.Errorf("%w: malformed stream event", ErrUnavailable)
		}
		if ev.Type == "" {
			ev.Type = name
		}
		name = ""
		delivered = true
		if eachErr := each(ev); eachErr != nil {
			return delivered, status, eachErr
		}
		if responsesTerminal(ev.Type) {
			return delivered, status, nil
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return delivered, status, mapTransportError(ctx, scanErr)
	}
	return delivered, status, fmt.Errorf("%w: stream ended before a terminal response event", ErrUnavailable)
}

func newSSEScanner(body io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	return scanner
}

func eventName(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "event:")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

func responsesTerminal(eventType string) bool {
	switch eventType {
	case "response.completed", "response.incomplete", "response.failed":
		return true
	default:
		return false
	}
}

func (c *OpenAIClient) do(ctx context.Context, path string, body []byte) (*http.Response, int, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("%w: build request", ErrUnavailable)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")

	res, err := c.http.Do(httpReq)
	if err != nil {
		return nil, 0, mapTransportError(ctx, err)
	}
	if res.StatusCode != http.StatusOK {
		upstream := readUpstreamError(res.Body)
		res.Body.Close()
		return nil, res.StatusCode, c.reject(path, res.StatusCode, upstream)
	}
	return res, res.StatusCode, nil
}

func rejectOpenAI(path string, status int, upstream upstreamError) error {
	if upstream.Message != "" && logsUpstreamMessage(status) {
		slog.Warn("openai upstream rejected the request", "path", path, "status", status,
			"code", upstream.Code, "message", upstream.Message)
	}
	return upstream.classify(status)
}
