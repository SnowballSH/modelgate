package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"

	"github.com/SnowballSH/modelgate/internal/oai"
)

// OpenRouterRouting is the provider object OpenRouter picks a host by. It is
// built from the model table alone: a client's own provider object is never
// decoded, so it cannot widen the hosts or the price.
type OpenRouterRouting struct {
	Only           []string           `json:"only"`
	ZDR            bool               `json:"zdr"`
	DataCollection string             `json:"data_collection"`
	MaxPrice       OpenRouterMaxPrice `json:"max_price"`
}

// OpenRouterMaxPrice is in USD per million tokens, the model table's unit.
type OpenRouterMaxPrice struct {
	Prompt     float64 `json:"prompt"`
	Completion float64 `json:"completion"`
}

type openRouterRequest struct {
	oai.ChatRequest
	Provider OpenRouterRouting `json:"provider"`
}

// openRouterExtras are the fields OpenRouter adds to a Chat Completions
// answer or chunk: what it charged, and the failure of a request whose 200
// was sent before the host failed. A failure after some output is reported on
// the choice instead of the answer.
type openRouterExtras struct {
	Error   *upstreamErrorBody `json:"error"`
	Choices []struct {
		Error        *upstreamErrorBody `json:"error"`
		FinishReason string             `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		Cost float64 `json:"cost"`
	} `json:"usage"`
}

func (e openRouterExtras) failure() *upstreamErrorBody {
	if e.Error != nil {
		return e.Error
	}
	for _, choice := range e.Choices {
		if choice.Error != nil {
			return choice.Error
		}
		if choice.FinishReason == "error" {
			return &upstreamErrorBody{}
		}
	}
	return nil
}

func (e openRouterExtras) cost() float64 {
	if e.Usage == nil {
		return 0
	}
	return e.Usage.Cost
}

type OpenRouterClient struct {
	http *OpenAIClient
}

func NewOpenRouterClient(baseURL, apiKey string, httpClient *http.Client) *OpenRouterClient {
	client := NewOpenAIClient(baseURL, apiKey, httpClient)
	client.reject = rejectOpenRouter
	return &OpenRouterClient{http: client}
}

// Route binds the client to one row's hosts and price.
func (c *OpenRouterClient) Route(routing OpenRouterRouting) RoutedOpenRouter {
	return RoutedOpenRouter{client: c.http, routing: routing}
}

type RoutedOpenRouter struct {
	client  *OpenAIClient
	routing OpenRouterRouting
}

func (r RoutedOpenRouter) encode(req oai.ChatRequest) ([]byte, error) {
	body, err := json.Marshal(openRouterRequest{ChatRequest: req, Provider: r.routing})
	if err != nil {
		return nil, fmt.Errorf("%w: encode request", ErrUnavailable)
	}
	return body, nil
}

// Chat returns the answer beside the error when a failed request reports
// usage, so the caller can book what was charged.
func (r RoutedOpenRouter) Chat(ctx context.Context, req oai.ChatRequest) (oai.ChatResponse, error) {
	req.Stream = false
	body, err := r.encode(req)
	if err != nil {
		return oai.ChatResponse{}, err
	}
	var resp oai.ChatResponse
	err = r.client.stream(func() (charged bool, status int, err error) {
		resp, status, err = r.chatOnce(ctx, body)
		return resp.Usage != (oai.Usage{}) || len(resp.Choices) > 0, status, err
	})
	return resp, err
}

func (r RoutedOpenRouter) chatOnce(ctx context.Context, body []byte) (oai.ChatResponse, int, error) {
	res, status, err := r.client.do(ctx, chatCompletionsPath, body)
	if err != nil {
		return oai.ChatResponse{}, status, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return oai.ChatResponse{}, status, mapTransportError(ctx, err)
	}
	var resp oai.ChatResponse
	var extras openRouterExtras
	if err := errors.Join(json.Unmarshal(raw, &resp), json.Unmarshal(raw, &extras)); err != nil {
		return oai.ChatResponse{}, status, fmt.Errorf("%w: decode response", ErrUnavailable)
	}
	resp.Usage.CostUSD = extras.cost()
	if failure := extras.failure(); failure != nil {
		status, err := inBodyFailure(*failure)
		return resp, status, err
	}
	return resp, status, nil
}

func (r RoutedOpenRouter) ChatStream(ctx context.Context, req oai.ChatRequest, each func(oai.ChatChunk) error) error {
	req.Stream = true
	body, err := r.encode(req)
	if err != nil {
		return err
	}
	return r.client.stream(func() (bool, int, error) {
		return r.client.chatStreamOnce(ctx, body, openRouterChunkDecoder(), each)
	})
}

// openRouterChunkDecoder decodes one stream. It restores OpenAI's usage chunk,
// which has no choices: OpenRouter's repeats the finished one. A failed chunk
// keeps only its usage, since its empty delta would read as a finished answer.
func openRouterChunkDecoder() chunkDecoder {
	finished := false
	return func(payload []byte) (oai.ChatChunk, int, error) {
		var chunk oai.ChatChunk
		var extras openRouterExtras
		if errors.Join(json.Unmarshal(payload, &chunk), json.Unmarshal(payload, &extras)) != nil {
			return oai.ChatChunk{}, http.StatusOK, errMalformedChunk
		}
		if chunk.Usage != nil {
			chunk.Usage.CostUSD = extras.cost()
		}
		if failure := extras.failure(); failure != nil {
			chunk.Choices = []oai.ChunkChoice{}
			status, err := inBodyFailure(*failure)
			return chunk, status, err
		}
		if finished && chunk.Usage != nil && !slices.ContainsFunc(chunk.Choices, carriesOutput) {
			chunk.Choices = []oai.ChunkChoice{}
		}
		finished = finished || slices.ContainsFunc(chunk.Choices, func(c oai.ChunkChoice) bool { return c.FinishReason != nil })
		return chunk, http.StatusOK, nil
	}
}

func carriesOutput(c oai.ChunkChoice) bool {
	return c.Delta.Content != "" || c.Delta.Refusal != nil || len(c.Delta.ToolCalls) > 0 || len(c.Delta.Annotations) > 0
}

func inBodyFailure(body upstreamErrorBody) (int, error) {
	status := body.status()
	return status, rejectOpenRouter(chatCompletionsPath, status, body.sanitized())
}

// rejectOpenRouter logs and classifies a failure. Every 403 names its type,
// since OpenRouter answers 403 for a spent key limit and for a flagged prompt
// alike, but no credential answer's message is logged.
func rejectOpenRouter(path string, status int, upstream upstreamError) error {
	message := upstream.Message
	if !logsUpstreamMessage(status) {
		message = ""
	}
	slog.Warn("openrouter upstream rejected the request", "path", path, "status", status,
		"error_type", upstream.ErrorType, "limit_source", upstream.LimitSource, "message", message)
	return classifyOpenRouter(status, upstream)
}

func classifyOpenRouter(status int, upstream upstreamError) error {
	class := func(sentinel error) error { return fmt.Errorf("%w: status %d", sentinel, status) }
	switch upstream.ErrorType {
	case "content_policy_violation", "refusal":
		return class(ErrInvalidRequest)
	case "context_length_exceeded":
		return class(ErrContextLengthExceeded)
	case "rate_limit_exceeded":
		return class(ErrRateLimited)
	case "provider_overloaded", "provider_unavailable", "server":
		return class(ErrUnavailable)
	}
	switch {
	case upstream.LimitSource == "openrouter_in_flight_budget":
		return class(ErrRateLimited)
	case upstream.Flagged:
		return class(ErrInvalidRequest)
	case status == http.StatusPaymentRequired,
		slices.Contains([]string{"authentication", "payment_required", "permission_denied"}, upstream.ErrorType):
		return class(ErrAuth)
	}
	return upstream.classify(status)
}
