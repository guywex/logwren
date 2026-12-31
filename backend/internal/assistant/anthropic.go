package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/toolrunner"
)

const (
	defaultAnthropicModel = "claude-opus-5-6"
	maxOutputTokens       = 16_000
)

// tunedModels accept an effort level and a fallback for refused requests. Other
// models get a plain request, because some reject these settings.
var tunedModels = map[string]bool{
	"claude-opus-5-6":   true,
	"claude-opus-5-5":   true,
	"claude-opus-5":     true,
	"claude-sonnet-5-6": true,
	"claude-sonnet-5-5": true,
	"claude-fable-5-2":  true,
	"claude-fable-5-1":  true,
}

type anthropicProvider struct {
	client anthropic.Client
	model  string
}

// NewAnthropic uses the Claude API. An empty model selects the default.
func NewAnthropic(apiKey, model string, opts ...option.RequestOption) Provider {
	if model == "" {
		model = defaultAnthropicModel
	}
	opts = append([]option.RequestOption{option.WithoutEnvironmentDefaults(), option.WithAPIKey(apiKey), option.WithMiddleware(limitResponse)}, opts...)
	return &anthropicProvider{client: anthropic.NewClient(opts...), model: model}
}

func (p *anthropicProvider) Name() string  { return "Anthropic" }
func (p *anthropicProvider) Model() string { return p.model }

func (p *anthropicProvider) Investigate(ctx context.Context, instructions, prompt string, tool Tool) (string, error) {
	schema, err := json.Marshal(tool.Schema)
	if err != nil {
		return "", err
	}
	sdkTool, err := toolrunner.NewBetaToolFromBytes(tool.Name, tool.Description, schema,
		func(ctx context.Context, input map[string]any) (anthropic.BetaToolResultBlockParamContentUnion, error) {
			var out anthropic.BetaToolResultBlockParamContentUnion
			raw, err := json.Marshal(input)
			if err != nil {
				return out, err
			}
			text, err := tool.Run(ctx, raw)
			out.OfText = &anthropic.BetaTextBlockParam{Text: text}
			return out, err
		})
	if err != nil {
		return "", err
	}

	params := anthropic.BetaMessageNewParams{
		Model:        p.model,
		MaxTokens:    maxOutputTokens,
		System:       []anthropic.BetaTextBlockParam{{Text: instructions}},
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		Messages:     []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(prompt))},
	}
	if tunedModels[p.model] {
		params.OutputConfig.Effort = anthropic.BetaOutputConfigEffortMedium
		// Security-related logs can trip a safety check. The API then lets
		// another model answer.
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
	}
	msg, err := p.client.Beta.Messages.NewToolRunner([]anthropic.BetaTool{sdkTool}, anthropic.BetaToolRunnerParams{
		BetaMessageNewParams: params,
		MaxIterations:        maxTurns,
		// Threads keep the conversation, and so the logs in it, on the server.
		DisableThread: true,
	}).RunToCompletion(ctx)
	if err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			return "", apiError(p.Name(), apiErr.StatusCode, apiErr.Message)
		}
		return "", fmt.Errorf("could not reach %s: %w", p.Name(), err)
	}

	switch msg.StopReason {
	case anthropic.BetaStopReasonEndTurn, anthropic.BetaStopReasonStopSequence:
	case anthropic.BetaStopReasonToolUse:
		return "", ErrInconclusive
	case anthropic.BetaStopReasonRefusal:
		return "", errors.New("the model declined to answer this question")
	default:
		return "", fmt.Errorf("the model stopped early (%s)", msg.StopReason)
	}
	var answer strings.Builder
	for _, block := range msg.Content {
		if text, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			answer.WriteString(text.Text)
		}
	}
	return answer.String(), nil
}

func apiError(provider string, status int, message string) error {
	if message == "" {
		message = "no details given"
	}
	return fmt.Errorf("%s replied with status %d: %s", provider, status, message)
}
