package assistant

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"donetick.com/core/internal/mcp"
)

// The assistant reads freely but never changes anything on its own: a call to
// a write tool becomes a proposed action the user applies, dismisses or, in
// trusted mode for low-risk actions, has applied for them with an undo.

// readTools run as soon as the model calls them.
var readTools = []string{
	"list_chores", "get_chore", "get_chore_history", "list_recent_activity",
	"list_labels", "list_projects", "list_things",
}

// proposalTools are offered to the model as proposals.
var proposalTools = []string{
	"create_chore", "update_chore", "archive_chore", "skip_chore", "complete_chore",
	"create_label", "update_label", "create_project", "update_project",
}

// undoTools may only be run to undo an applied action.
var undoTools = []string{
	"delete_chore", "delete_label", "delete_project", "unarchive_chore", "archive_chore",
	"update_chore", "update_label", "update_project",
}

const summaryHelp = "One short sentence, in the user's language, shown on the card the user approves, " +
	"saying what this change does. Use names, not ids. Example: Move “Vacuum” to Saturday."

const refHelp = ` A change proposed earlier in this turn can be referred to by its action reference, ` +
	`for example "$p1", in place of the id it will create.`

// Action is a change the model proposed.
type Action struct {
	ID        string          `json:"id"`
	Tool      string          `json:"tool"`
	Args      json.RawMessage `json:"args"`
	Summary   string          `json:"summary"`
	Risk      string          `json:"risk"`
	DependsOn []string        `json:"dependsOn,omitempty"`
	Status    string          `json:"status"`
	Error     string          `json:"error,omitempty"`
	CreatedID int             `json:"createdId,omitempty"`
	Undo      []UndoStep      `json:"undo,omitempty"`
}

// UndoStep is a tool call that reverts part of an applied action.
type UndoStep struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

const (
	riskLow  = "low"
	riskHigh = "high"

	statusProposed = "proposed"
	statusApplied  = "applied"
	statusFailed   = "failed"
)

// buildTools returns the tools offered to the model: the read tools and the
// proposal tools of the MCP server, plus the assistant's own.
func buildTools() []ToolDef {
	var out []ToolDef
	for _, t := range mcp.Tools() {
		switch {
		case slices.Contains(readTools, t.Name):
			out = append(out, ToolDef{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
		case slices.Contains(proposalTools, t.Name):
			out = append(out, ToolDef{
				Name: t.Name,
				Description: "Propose to the user: " + lowerFirst(t.Description) +
					" Nothing changes until the user approves it.",
				Schema: proposalSchema(t.Name, t.InputSchema),
			})
		}
	}
	out = append(out, ToolDef{
		Name: "list_circle_members",
		Description: "List the people in the user's circle (household or team) with their user ids, names and roles. " +
			"Use it to turn user ids in chores into names.",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	}, ToolDef{
		Name: "get_workload",
		Description: "Summarize how chores are spread across the circle: for each member, the active chores assigned to them, " +
			"how many are overdue or due in the next 7 days, and what they completed and the points they earned in the last 30 days. " +
			"Use it before proposing to rebalance or reassign chores.",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	})
	return out
}

// proposalSchema copies a tool's schema, adds the summary every proposal
// carries, and lets ids that a proposal of the same turn will create be given
// as references.
func proposalSchema(name string, in map[string]any) map[string]any {
	out := deepCopy(in)
	props, _ := out["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		out["properties"] = props
	}
	props["summary"] = map[string]any{"type": "string", "description": summaryHelp}
	required := []string{"summary"}
	switch r := out["required"].(type) {
	case []string:
		required = append(required, r...)
	case []any:
		for _, v := range r {
			if s, ok := v.(string); ok {
				required = append(required, s)
			}
		}
	}
	out["required"] = required

	if name == "create_chore" || name == "update_chore" {
		if labels, ok := props["labels"].(map[string]any); ok {
			labels["items"] = map[string]any{"type": []string{"integer", "string"}}
			labels["description"] = fmt.Sprint(labels["description"]) + refHelp
		}
		if project, ok := props["projectId"].(map[string]any); ok {
			project["type"] = []string{"integer", "string", "null"}
			project["description"] = fmt.Sprint(project["description"]) + refHelp
		}
	}
	return out
}

func deepCopy(in map[string]any) map[string]any {
	raw, _ := json.Marshal(in)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// lowRiskUpdates are the fields of a chore the assistant may change in
// trusted mode without asking: they tidy a chore up without moving it in
// time or handing it to somebody else.
var lowRiskUpdates = []string{"id", "name", "description", "labels", "priority", "projectId"}

// classify decides how much a proposed action needs the user's eyes.
func classify(tool string, args map[string]json.RawMessage, userID int) string {
	switch tool {
	case "create_label", "create_project":
		return riskLow
	case "create_chore":
		if raw, ok := args["assignees"]; ok {
			var assignees []int
			if json.Unmarshal(raw, &assignees) != nil {
				return riskHigh
			}
			for _, a := range assignees {
				if a != userID {
					return riskHigh
				}
			}
		}
		if raw, ok := args["assignedTo"]; ok && string(raw) != "null" && string(raw) != strconv.Itoa(userID) {
			return riskHigh
		}
		return riskLow
	case "update_chore":
		for key := range args {
			if !slices.Contains(lowRiskUpdates, key) {
				return riskHigh
			}
		}
		return riskLow
	}
	return riskHigh
}

var refPattern = regexp.MustCompile(`^\$(p\d+)$`)

// dependencies lists the actions an action's arguments refer to.
func dependencies(args map[string]json.RawMessage) []string {
	var out []string
	visit := func(raw json.RawMessage) {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if m := refPattern.FindStringSubmatch(s); m != nil && !slices.Contains(out, m[1]) {
				out = append(out, m[1])
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(args)) {
		raw := args[key]
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) == nil {
			for _, item := range list {
				visit(item)
			}
			continue
		}
		visit(raw)
	}
	return out
}

// resolveRefs replaces references to earlier actions with the ids they
// created. It fails when an action referred to has not been applied.
func resolveRefs(args json.RawMessage, created map[string]int) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return nil, fmt.Errorf("arguments must be a JSON object")
	}
	resolve := func(raw json.RawMessage) (json.RawMessage, error) {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return raw, nil
		}
		m := refPattern.FindStringSubmatch(s)
		if m == nil {
			return raw, nil
		}
		id, ok := created[m[1]]
		if !ok {
			return nil, fmt.Errorf("it depends on %s, which was not applied", m[1])
		}
		return json.RawMessage(strconv.Itoa(id)), nil
	}
	for key, raw := range fields {
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) == nil {
			for i, item := range list {
				resolved, err := resolve(item)
				if err != nil {
					return nil, err
				}
				list[i] = resolved
			}
			fields[key], _ = json.Marshal(list)
			continue
		}
		resolved, err := resolve(raw)
		if err != nil {
			return nil, err
		}
		fields[key] = resolved
	}
	return json.Marshal(fields)
}

// createdID finds the id of the record a create call made in its response.
func createdID(body []byte) (int, bool) {
	var envelope struct {
		Res json.RawMessage `json:"res"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Res != nil {
		body = envelope.Res
	}
	var id int
	if json.Unmarshal(body, &id) == nil && id > 0 {
		return id, true
	}
	var record struct {
		ID int `json:"id"`
	}
	if json.Unmarshal(body, &record) == nil && record.ID > 0 {
		return record.ID, true
	}
	return 0, false
}

// inverseChoreUpdate builds the update_chore arguments that put back the
// fields an update is about to change, from the chore as it is now.
func inverseChoreUpdate(id int, given map[string]json.RawMessage, current map[string]json.RawMessage) json.RawMessage {
	out := map[string]json.RawMessage{"id": json.RawMessage(strconv.Itoa(id))}
	for key := range given {
		switch key {
		case "id", "summary":
		case "dueDate":
			if v, ok := current["nextDueDate"]; ok && string(v) != "null" {
				out["dueDate"] = v
			}
		case "labels":
			var labels []struct {
				ID int `json:"id"`
			}
			_ = json.Unmarshal(current["labelsV2"], &labels)
			ids := make([]int, 0, len(labels))
			for _, l := range labels {
				ids = append(ids, l.ID)
			}
			out["labels"], _ = json.Marshal(ids)
		case "assignees":
			var assignees []struct {
				UserID int `json:"userId"`
			}
			_ = json.Unmarshal(current["assignees"], &assignees)
			ids := make([]int, 0, len(assignees))
			for _, a := range assignees {
				ids = append(ids, a.UserID)
			}
			out["assignees"], _ = json.Marshal(ids)
		case "projectId", "description", "assignedTo", "points":
			if v, ok := current[key]; ok {
				out[key] = v
			} else {
				out[key] = json.RawMessage("null")
			}
		default:
			if v, ok := current[key]; ok && string(v) != "null" {
				out[key] = v
			}
		}
	}
	raw, _ := json.Marshal(out)
	return raw
}
