package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/SnowballSH/modelgate/internal/models"
	"github.com/SnowballSH/modelgate/internal/oai"
	"github.com/SnowballSH/modelgate/internal/provider"
	"github.com/SnowballSH/modelgate/internal/translate"
)

type failFunc func(code, message string)

// preparedCall is a request translated for its model's upstream, before any
// shared capacity is taken: what the translation dropped, and how to serve it
// once admitted.
type preparedCall struct {
	dropped []string
	images  translate.ImageLoad
	serve   func(ctx context.Context, call admittedCall, fail failFunc)
}

// prepare translates for the row's upstream; search, when set, is the web
// search the gateway has already admitted for this row.
func (h *PublicHandler) prepare(req oai.ChatRequest, model models.Model, keyID string, search *translate.WebSearchTool) (preparedCall, error) {
	outputCap := model.OutputCapDefault(h.defaultMaxTokens)
	cacheKey := translate.NamespacedCacheKey(keyID, string(req.PromptCacheKey))
	switch {
	case model.Provider == models.ProviderAnthropic:
		return h.prepareAnthropic(req, translate.AnthropicOptions{
			ProviderModel:    model.ProviderModel,
			DefaultMaxTokens: outputCap,
			DropSampling:     model.DropsSampling,
			ImageInput:       model.ImageInput,
			CacheTTL:         model.CacheTTL,
			WebSearch:        search,
		})
	case model.UpstreamAPI == models.UpstreamResponses:
		return h.prepareResponses(req, translate.ResponsesOptions{
			ProviderModel:    model.ProviderModel,
			DefaultMaxTokens: outputCap,
			DropSampling:     model.DropsSampling,
			ImageInput:       model.ImageInput,
			PromptCacheKey:   cacheKey,
			WebSearch:        search,
		})
	case search != nil:
		return preparedCall{}, errors.New("web search is not supported on the chat_completions upstream")
	default:
		imageParts, err := translate.CountImageParts(req.Messages)
		if err != nil {
			return preparedCall{}, err
		}
		if model.Provider == models.ProviderOpenRouter {
			if err := refuseServerTools(req.Tools); err != nil {
				return preparedCall{}, err
			}
		}
		up := passthroughRequest(req, model, outputCap, cacheKey)
		client := h.completerFor(model)
		return preparedCall{
			dropped: translate.PassthroughDropped(req, model.DropsSampling),
			images:  translate.ImageLoad{Count: imageParts},
			serve: func(ctx context.Context, call admittedCall, _ failFunc) {
				h.chatPassthrough(ctx, call, client, up)
			},
		}, nil
	}
}

// refuseServerTools keeps out the tools OpenRouter runs and bills itself:
// their cost is not reserved, the key's web-search switch does not govern them
// and their backends are outside the row's zero-retention routing.
func refuseServerTools(tools []oai.Tool) error {
	for _, tool := range tools {
		if tool.Type != "function" {
			return fmt.Errorf("unsupported tool type: %q", tool.Type)
		}
	}
	return nil
}

func (h *PublicHandler) completerFor(model models.Model) chatCompleter {
	if model.Provider != models.ProviderOpenRouter {
		return h.up.OpenAI
	}
	ceiling := model.WorstCasePricing()
	return h.up.OpenRouter.Route(provider.OpenRouterRouting{
		Only:           model.OpenRouterHosts,
		ZDR:            true,
		DataCollection: "deny",
		MaxPrice:       provider.OpenRouterMaxPrice{Prompt: ceiling.InputUSDPerMTok, Completion: ceiling.OutputUSDPerMTok},
	})
}

func (h *PublicHandler) prepareAnthropic(req oai.ChatRequest, opts translate.AnthropicOptions) (preparedCall, error) {
	areq, err := translate.ToAnthropicWith(req, opts)
	if err != nil {
		return preparedCall{}, err
	}
	return preparedCall{
		dropped: opts.Dropped(req),
		images:  translate.AnthropicImageLoad(areq),
		serve: func(ctx context.Context, call admittedCall, _ failFunc) {
			h.chatAnthropic(ctx, call, areq)
		},
	}, nil
}

func (h *PublicHandler) prepareResponses(req oai.ChatRequest, opts translate.ResponsesOptions) (preparedCall, error) {
	rreq, err := translate.ToResponsesWith(req, opts)
	if err != nil {
		return preparedCall{}, err
	}
	return preparedCall{
		dropped: opts.Dropped(req),
		images:  translate.ResponsesImageLoad(rreq),
		serve: func(ctx context.Context, call admittedCall, fail failFunc) {
			h.chatResponses(ctx, call, rreq, fail)
		},
	}, nil
}

// passthroughRequest forwards the request nearly verbatim: the public wire
// format is already OpenAI's, so only the model name, the default output cap,
// the cache key's namespace and the row's sampling rule need modelgate's hand.
func passthroughRequest(req oai.ChatRequest, model models.Model, outputCap int, cacheKey string) oai.ChatRequest {
	up := req
	up.Model = model.ProviderModel
	up.WebSearchOptions = nil
	up.PromptCacheKey = oai.CacheKey(cacheKey)
	if up.MaxTokens == nil && up.MaxCompletionTokens == nil {
		up.MaxCompletionTokens = &outputCap
	}
	if model.DropsSampling {
		up.Temperature, up.TopP = nil, nil
	}
	if model.Provider == models.ProviderOpenRouter {
		up.MaxTokens, up.MaxCompletionTokens = singleOutputCap(up), nil
	}
	return up
}

// singleOutputCap is the larger of a request's two caps, for a provider whose
// hosts honour only max_tokens: a cap a host ignored would bound neither the
// answer nor its reservation.
func singleOutputCap(req oai.ChatRequest) *int {
	if req.MaxTokens == nil || (req.MaxCompletionTokens != nil && *req.MaxCompletionTokens > *req.MaxTokens) {
		return req.MaxCompletionTokens
	}
	return req.MaxTokens
}
