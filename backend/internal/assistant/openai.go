package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/packages/param"
	"github.com/openai/openai-go/v4/responses"
)

const defaultOpenAIModel = "gpt-6.2-sol"

type openAIProvider struct {
	client openai.Client
	model  string
}

// NewOpenAI uses the OpenAI Responses API, or a compatible server if baseURL is
// not empty. An empty model selects the default. The SDK sends a key over HTTPS
// or to this computer only, so other servers without TLS need an empty key.
func NewOpenAI(apiKey, model, baseURL string) Provider {
	if model == "" {
		model = defaultOpenAIModel
	}
	opts := []option.RequestOption{option.WithMiddleware(limitResponse)}
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL), option.WithUnsafeAllowHTTP())
	}
	return &openAIProvider{client: openai.NewClient(opts...), model: model}
}

func (p *openAIProvider) Name() string  { return "OpenAI" }
func (p *openAIProvider) Model() string { return p.model }

func (p *openAIProvider) Investigate(ctx context.Context, instructions, prompt string, tool Tool) (string, error) {
	input := responses.ResponseInputParam{responses.ResponseInputItemUnionParam{
		OfMessage: &responses.EasyInputMessageParam{
			Role:    responses.EasyInputMessageRoleUser,
			Content: responses.EasyInputMessageContentUnionParam{OfString: openai.String(prompt)},
		},
	}}

	for turn := range maxTurns {
		toolChoice := responses.ToolChoiceOptionsAuto
		if turn == 0 {
			toolChoice = responses.ToolChoiceOptionsRequired // look before answering
		}
		res, err := p.client.Responses.New(ctx, responses.ResponseNewParams{
			Model:           p.model,
			Instructions:    openai.String(instructions),
			MaxOutputTokens: openai.Int(maxOutputTokens),
			Tools: []responses.ToolUnionParam{
				responses.ToolParamOfFunctionWithDescription(tool.Name, tool.Description, tool.Schema, true),
			},
			ToolChoice: responses.ResponseNewParamsToolChoiceUnion{OfToolChoiceMode: openai.Opt(toolChoice)},
			Input:      responses.ResponseNewParamsInputUnion{OfInputItemList: input},
			// Do not keep the conversation, and so the logs in it, on the
			// server. The model's reasoning then has to travel with it.
			Store:   openai.Bool(false),
			Include: []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent},
		})
		if err != nil {
			var apiErr *openai.Error
			if errors.As(err, &apiErr) {
				return "", apiError(p.Name(), apiErr.StatusCode, apiErr.Message)
			}
			return "", fmt.Errorf("could not reach %s: %w", p.Name(), err)
		}
		if res.Status != responses.ResponseStatusCompleted {
			reason := res.IncompleteDetails.Reason
			if res.Error.Message != "" {
				reason = res.Error.Message
			}
			return "", fmt.Errorf("the model stopped early (%s: %s)", res.Status, reason)
		}

		var outputs responses.ResponseInputParam
		for _, item := range res.Output {
			input = append(input, param.Override[responses.ResponseInputItemUnionParam](json.RawMessage(item.RawJSON())))
			switch item.Type {
			case "function_call":
				call := item.AsFunctionCall()
				outputs = append(outputs, responses.ResponseInputItemUnionParam{
					OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
						CallID: openai.String(call.CallID),
						Output: responses.ResponseInputItemFunctionCallOutputOutputUnionParam{
							OfString: openai.String(runTool(ctx, tool, call)),
						},
					},
				})
			case "message":
				for _, part := range item.Content {
					if part.Type == "refusal" {
						return "", errors.New("the model declined to answer this question")
					}
				}
			}
		}
		if len(outputs) == 0 {
			return res.OutputText(), nil
		}
		input = append(input, outputs...)
	}
	return "", ErrInconclusive
}

func runTool(ctx context.Context, tool Tool, call responses.ResponseFunctionToolCall) string {
	if call.Name != tool.Name {
		return fmt.Sprintf("Error: there is no tool named %q", call.Name)
	}
	out, err := tool.Run(ctx, json.RawMessage(call.Arguments))
	if err != nil {
		return "Error: " + err.Error()
	}
	return out
}
