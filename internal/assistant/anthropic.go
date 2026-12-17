package assistant

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const (
	defaultClaudeChatModel = "claude-sonnet-5-5"
	defaultClaudeFastModel = "claude-haiku-5-5"
)

// claude runs turns on the Claude API with a manual tool loop: the loop is
// ours because write tools are turned into proposals for the user to approve.
type claude struct {
	client anthropic.Client
	// fallbacks asks the API to re-run a declined request on another model.
	// Only the first-party API offers it.
	fallbacks bool
}

func newClaude(apiKey, baseURL string) *claude {
	var opts []option.RequestOption
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return &claude{client: anthropic.NewClient(opts...), fallbacks: baseURL == ""}
}

func (p *claude) Name() string { return "anthropic" }

func (p *claude) Run(ctx context.Context, req Request, execute Executor) (string, error) {
	tools := make([]anthropic.BetaToolUnionParam, 0, len(req.Tools))
	for _, t := range req.Tools {
		extra := map[string]any{}
		for k, v := range t.Schema {
			if k != "type" && k != "properties" && k != "required" {
				extra[k] = v
			}
		}
		var required []string
		switch r := t.Schema["required"].(type) {
		case []string:
			required = r
		case []any:
			for _, v := range r {
				if s, ok := v.(string); ok {
					required = append(required, s)
				}
			}
		}
		tool := anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{
				Properties:  t.Schema["properties"],
				Required:    required,
				ExtraFields: extra,
			},
		}
		tools = append(tools, anthropic.BetaToolUnionParam{OfTool: &tool})
	}

	var messages []anthropic.BetaMessageParam
	for _, t := range mergeTurns(req.Turns) {
		if t.Role == "user" {
			messages = append(messages, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(t.Text)))
		} else {
			messages = append(messages, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{
				Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(t.Text)},
			}})
		}
	}
	if len(messages) == 0 {
		return "", errors.New("nothing to answer")
	}

	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(req.Model),
		MaxTokens: 16000,
		// The system prompt and tools are the same on every request of a
		// conversation; caching them makes later rounds cheap and fast.
		System: []anthropic.BetaTextBlockParam{{
			Text:         req.System,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Tools: tools,
	}
	if req.Fast {
		params.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortLow}
	} else {
		params.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortMedium}
	}
	// Haiku has no server-side fallback.
	if p.fallbacks && !strings.Contains(req.Model, "haiku") {
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}

	for round := 0; round <= req.MaxRounds; round++ {
		params.Messages = messages
		resp, err := p.client.Beta.Messages.New(ctx, params)
		if err != nil {
			return "", fmt.Errorf("claude: %w", err)
		}
		if resp.StopReason == anthropic.BetaStopReasonRefusal {
			return "", ErrRefused
		}
		// Keep the whole response, thinking blocks included, so the next
		// round continues from exactly what the model wrote.
		messages = append(messages, resp.ToParam())

		var text strings.Builder
		var results []anthropic.BetaContentBlockParamUnion
		for _, block := range resp.Content {
			switch b := block.AsAny().(type) {
			case anthropic.BetaTextBlock:
				text.WriteString(b.Text)
			case anthropic.BetaToolUseBlock:
				out := execute(ctx, ToolCall{ID: b.ID, Name: b.Name, Input: []byte(b.JSON.Input.Raw())})
				results = append(results, anthropic.NewBetaToolResultBlock(b.ID, out.Text, out.IsError))
			}
		}
		if resp.StopReason != anthropic.BetaStopReasonToolUse || len(results) == 0 {
			if resp.StopReason == anthropic.BetaStopReasonMaxTokens && text.Len() == 0 {
				return "", errors.New("claude: the answer was cut off")
			}
			return strings.TrimSpace(text.String()), nil
		}
		messages = append(messages, anthropic.NewBetaUserMessage(results...))
	}
	return "", ErrTooManyRounds
}
