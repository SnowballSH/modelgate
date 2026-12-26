// Package oai defines the subset of the OpenAI Chat Completions wire
// format that modelgate accepts and produces.
package oai

import "encoding/json"

type ChatRequest struct {
	Model               string          `json:"model"`
	Messages            []Message       `json:"messages"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	FrequencyPenalty    *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty     *float64        `json:"presence_penalty,omitempty"`
	Seed                *int64          `json:"seed,omitempty"`
	N                   *int            `json:"n,omitempty"`
	Logprobs            *bool           `json:"logprobs,omitempty"`
	TopLogprobs         *int            `json:"top_logprobs,omitempty"`
	LogitBias           json.RawMessage `json:"logit_bias,omitempty"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	ResponseFormat      json.RawMessage `json:"response_format,omitempty"`
	Stop                json.RawMessage `json:"stop,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	Tools               []Tool          `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	User                string          `json:"user,omitempty"`
	PromptCacheKey      CacheKey        `json:"prompt_cache_key,omitempty"`
	// WebSearchOptions stays raw so the gateway decides, per key and model,
	// whether to read it strictly or drop it; see ParseWebSearchOptions.
	WebSearchOptions json.RawMessage `json:"web_search_options,omitempty"`
}

// CacheKey is a client's prompt_cache_key. A value that is not a JSON string
// decodes to the empty key, which is neither forwarded nor an error.
type CacheKey string

func (k *CacheKey) UnmarshalJSON(data []byte) error {
	var key string
	if json.Unmarshal(data, &key) != nil {
		key = ""
	}
	*k = CacheKey(key)
	return nil
}

// ForcesToolCall reports whether tool_choice obliges the model to call a
// tool rather than leaving the choice to it: "required", a named function or
// custom tool, or an allowed_tools set in required mode.
func (r ChatRequest) ForcesToolCall() bool {
	var mode string
	if json.Unmarshal(r.ToolChoice, &mode) == nil {
		return mode == "required"
	}
	var choice struct {
		Type         string `json:"type"`
		AllowedTools struct {
			Mode string `json:"mode"`
		} `json:"allowed_tools"`
	}
	if json.Unmarshal(r.ToolChoice, &choice) != nil {
		return false
	}
	switch choice.Type {
	case "function", "custom":
		return true
	case "allowed_tools":
		return choice.AllowedTools.Mode == "required"
	}
	return false
}

// Message is a request message. Content is either a JSON string or an
// array of content parts; modelgate accepts text parts only.
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type ContentPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ChatResponse struct {
	ID                string   `json:"id"`
	Object            string   `json:"object"`
	Created           int64    `json:"created"`
	Model             string   `json:"model"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
	Choices           []Choice `json:"choices"`
	Usage             Usage    `json:"usage"`
}

// Choice.Logprobs and ChunkChoice.Logprobs carry an upstream's token log
// probabilities through the passthrough path unread; the translated paths
// refuse logprobs and leave them empty.
type Choice struct {
	Index        int             `json:"index"`
	Message      ResponseMessage `json:"message"`
	Logprobs     json.RawMessage `json:"logprobs,omitempty"`
	FinishReason string          `json:"finish_reason"`
}

// ResponseMessage.Refusal carries a declined answer, which is distinct from
// an empty Content: a completion that drops the refusal reads as a successful
// blank answer, and the caller retries a request the provider already refused.
type ResponseMessage struct {
	Role        string       `json:"role"`
	Content     *string      `json:"content"`
	Refusal     *string      `json:"refusal,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	Annotations []Annotation `json:"annotations,omitempty"`
}

type Usage struct {
	PromptTokens            int64                    `json:"prompt_tokens"`
	CompletionTokens        int64                    `json:"completion_tokens"`
	TotalTokens             int64                    `json:"total_tokens"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	// CostUSD is what the provider says it charged, zero when it does not say.
	// It feeds booking only and is never on the public wire.
	CostUSD float64 `json:"-"`
}

type PromptTokensDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

type CompletionTokensDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

type ChatChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage,omitempty"`
}

type ChunkChoice struct {
	Index        int             `json:"index"`
	Delta        Delta           `json:"delta"`
	Logprobs     json.RawMessage `json:"logprobs,omitempty"`
	FinishReason *string         `json:"finish_reason"`
}

type Delta struct {
	Role        string          `json:"role,omitempty"`
	Content     string          `json:"content,omitempty"`
	Refusal     *string         `json:"refusal,omitempty"`
	ToolCalls   []ChunkToolCall `json:"tool_calls,omitempty"`
	Annotations []Annotation    `json:"annotations,omitempty"`
}

// ChunkToolCall streams one tool call's incremental state. The first
// chunk for a call carries ID/Type/Function.Name; later chunks carry
// only Function.Arguments fragments.
type ChunkToolCall struct {
	Index    int                `json:"index"`
	ID       string             `json:"id,omitempty"`
	Type     string             `json:"type,omitempty"`
	Function *ChunkFunctionCall `json:"function,omitempty"`
}

type ChunkFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type ModelsResponse struct {
	Object string      `json:"object"`
	Data   []ModelInfo `json:"data"`
}

type ModelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

type ErrorDetail struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Code    string  `json:"code"`
	Param   *string `json:"param,omitempty"`
}
