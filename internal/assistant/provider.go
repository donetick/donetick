package assistant

import (
	"context"
	"encoding/json"
	"errors"
)

// The assistant talks to a model through a Provider, so the same tools and
// prompts work with Claude and with OpenAI-compatible APIs.

// Turn is one message of the visible conversation.
type Turn struct {
	Role string `json:"role"` // "user" or "assistant"
	Text string `json:"text"`
}

// ToolDef is a tool offered to the model.
type ToolDef struct {
	Name        string
	Description string
	Schema      map[string]any // JSON Schema of an object
}

// ToolCall is a call the model asked for.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolOutput is what a tool call returned, shown to the model.
type ToolOutput struct {
	Text    string
	IsError bool
}

// Executor carries out a tool call for the model.
type Executor func(ctx context.Context, call ToolCall) ToolOutput

// Request is one turn of the assistant: the model may call tools any number
// of times, up to MaxRounds, before it answers.
type Request struct {
	Model     string
	Fast      bool // a quick, simple job: spend less effort
	System    string
	Turns     []Turn
	Tools     []ToolDef
	MaxRounds int
}

// Provider runs a turn to completion and returns the model's answer.
type Provider interface {
	Name() string
	Run(ctx context.Context, req Request, execute Executor) (string, error)
}

// ErrRefused means the model declined the request.
var ErrRefused = errors.New("the model declined this request")

// ErrTooManyRounds means the model kept calling tools past the cap.
var ErrTooManyRounds = errors.New("the assistant needed too many steps")

// mergeTurns drops empty turns and joins consecutive turns of the same role,
// and makes sure the conversation starts with the user, as every provider
// requires.
func mergeTurns(turns []Turn) []Turn {
	out := make([]Turn, 0, len(turns))
	for _, t := range turns {
		if t.Text == "" || (t.Role != "user" && t.Role != "assistant") {
			continue
		}
		if len(out) == 0 && t.Role != "user" {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Role == t.Role {
			out[n-1].Text += "\n\n" + t.Text
			continue
		}
		out = append(out, t)
	}
	return out
}
