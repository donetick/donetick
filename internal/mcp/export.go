package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
)

// ToolInfo describes one of the MCP tools to another part of Donetick, such
// as the assistant, that offers them to a model of its own.
type ToolInfo struct {
	Name        string
	Description string
	InputSchema map[string]any
	ReadOnly    bool
	Destructive bool
}

// Tools lists every tool, in the same fixed order as tools/list.
func Tools() []ToolInfo {
	out := make([]ToolInfo, 0, len(tools))
	for _, t := range tools {
		out = append(out, ToolInfo{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: map[string]any(t.InputSchema),
			ReadOnly:    t.Annotations.ReadOnlyHint,
			Destructive: t.Annotations.DestructiveHint,
		})
	}
	return out
}

// ErrUnknownTool is returned by RunTool for a name no tool has.
var ErrUnknownTool = errors.New("unknown tool")

// ToolResult is the outcome of a tool call: the API's answer as text, or an
// explanation of why it failed that a model can act on.
type ToolResult struct {
	Text    string
	IsError bool
	Status  int
	Body    []byte
}

// RunTool runs a tool as the user who sent the request c, with that request's
// own credentials, exactly as the MCP endpoint would. An error means the
// server failed; anything the caller got wrong is in the result.
func (h *Handler) RunTool(c *gin.Context, userID int, name string, arguments json.RawMessage) (ToolResult, error) {
	t, ok := findTool(name)
	if !ok {
		return ToolResult{}, fmt.Errorf("%w: %s", ErrUnknownTool, name)
	}
	if len(arguments) == 0 {
		arguments = json.RawMessage("{}")
	}
	response, err := t.run(&session{
		userID: userID,
		call:   func(call apiCall) (apiResponse, error) { return h.callAPI(c, call) },
	}, arguments)
	var refused *refusal
	var internal *internalError
	switch {
	case errors.As(err, &internal):
		return ToolResult{}, err
	case errors.As(err, &refused):
		response = refused.response
	case err != nil:
		return ToolResult{Text: fmt.Sprintf("Invalid arguments for %s: %s", name, err), IsError: true}, nil
	}
	if !response.ok() {
		return ToolResult{Text: apiErrorText(response), IsError: true, Status: response.status, Body: response.body}, nil
	}
	text := strings.TrimSpace(string(unescapeHTML(response.body)))
	if text == "" || text == "{}" {
		text = "Done."
	}
	return ToolResult{Text: text, Status: response.status, Body: response.body}, nil
}

// Get sends a GET request to the API as the user who sent c and returns the
// body with any {"res": ...} envelope removed.
func (h *Handler) Get(c *gin.Context, path string) ([]byte, error) {
	response, err := h.callAPI(c, apiCall{method: "GET", path: path})
	if err != nil {
		return nil, err
	}
	if !response.ok() {
		return nil, errors.New(apiErrorText(response))
	}
	return unwrap(response.body), nil
}
