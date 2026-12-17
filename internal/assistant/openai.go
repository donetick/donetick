package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const defaultOpenAIBaseURL = "https://api.openai.com/v1"

// openAICompatible runs turns on any API that speaks the OpenAI chat
// completions protocol with function calling: OpenAI, Ollama, LM Studio,
// vLLM, OpenRouter and the like. Self-hosters bring their own.
type openAICompatible struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

func newOpenAICompatible(apiKey, baseURL string) *openAICompatible {
	if baseURL == "" {
		baseURL = defaultOpenAIBaseURL
	}
	return &openAICompatible{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		http:    &http.Client{Timeout: 3 * time.Minute},
	}
}

func (p *openAICompatible) Name() string { return "openai" }

type oaMessage struct {
	Role       string       `json:"role"`
	Content    *string      `json:"content"`
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
}

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type oaResponse struct {
	Choices []struct {
		Message      oaMessage `json:"message"`
		FinishReason string    `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func text(s string) *string { return &s }

func (p *openAICompatible) Run(ctx context.Context, req Request, execute Executor) (string, error) {
	messages := []oaMessage{{Role: "system", Content: text(req.System)}}
	for _, t := range mergeTurns(req.Turns) {
		messages = append(messages, oaMessage{Role: t.Role, Content: text(t.Text)})
	}
	if len(messages) == 1 {
		return "", errors.New("nothing to answer")
	}
	tools := make([]oaTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		var tool oaTool
		tool.Type = "function"
		tool.Function.Name = t.Name
		tool.Function.Description = t.Description
		tool.Function.Parameters = t.Schema
		tools = append(tools, tool)
	}

	for round := 0; round <= req.MaxRounds; round++ {
		resp, err := p.complete(ctx, map[string]any{
			"model":    req.Model,
			"messages": messages,
			"tools":    tools,
		})
		if err != nil {
			return "", err
		}
		if len(resp.Choices) == 0 {
			return "", errors.New("openai: empty response")
		}
		choice := resp.Choices[0]
		msg := choice.Message
		msg.Role = "assistant"
		messages = append(messages, msg)
		if len(msg.ToolCalls) == 0 {
			if choice.FinishReason == "content_filter" {
				return "", ErrRefused
			}
			if msg.Content == nil {
				return "", nil
			}
			return strings.TrimSpace(*msg.Content), nil
		}
		for i, call := range msg.ToolCalls {
			id := call.ID
			if id == "" {
				// Some local servers leave ids out.
				id = fmt.Sprintf("call_%d_%d", round, i)
				msg.ToolCalls[i].ID = id
			}
			input := json.RawMessage(call.Function.Arguments)
			if !json.Valid(input) {
				input = json.RawMessage("{}")
			}
			out := execute(ctx, ToolCall{ID: id, Name: call.Function.Name, Input: input})
			content := out.Text
			if out.IsError {
				content = "Error: " + content
			}
			messages = append(messages, oaMessage{Role: "tool", ToolCallID: id, Content: text(content)})
		}
	}
	return "", ErrTooManyRounds
}

func (p *openAICompatible) complete(ctx context.Context, body map[string]any) (*oaResponse, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	response, err := p.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	var out oaResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("openai: HTTP %d: unreadable response", response.StatusCode)
	}
	if response.StatusCode >= 300 || out.Error != nil {
		reason := http.StatusText(response.StatusCode)
		if out.Error != nil && out.Error.Message != "" {
			reason = out.Error.Message
		}
		return nil, fmt.Errorf("openai: HTTP %d: %s", response.StatusCode, reason)
	}
	return &out, nil
}
