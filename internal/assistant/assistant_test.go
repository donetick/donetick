package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func args(t *testing.T, s string) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestClassify(t *testing.T) {
	cases := []struct {
		tool, args, want string
	}{
		{"create_label", `{"name":"Garden"}`, riskLow},
		{"create_project", `{"name":"Garage"}`, riskLow},
		{"create_chore", `{"name":"Water plants"}`, riskLow},
		{"create_chore", `{"name":"Water plants","assignees":[7]}`, riskLow},
		{"create_chore", `{"name":"Water plants","assignees":[7,9]}`, riskHigh},
		{"create_chore", `{"name":"Water plants","assignedTo":9}`, riskHigh},
		{"update_chore", `{"id":3,"labels":[1,"$p1"],"priority":2}`, riskLow},
		{"update_chore", `{"id":3,"dueDate":"2026-12-20T18:00:00Z"}`, riskHigh},
		{"update_chore", `{"id":3,"assignedTo":9}`, riskHigh},
		{"archive_chore", `{"id":3}`, riskHigh},
		{"complete_chore", `{"id":3}`, riskHigh},
	}
	for _, c := range cases {
		if got := classify(c.tool, args(t, c.args), 7); got != c.want {
			t.Errorf("classify(%s, %s) = %s, want %s", c.tool, c.args, got, c.want)
		}
	}
}

func TestRefs(t *testing.T) {
	a := args(t, `{"name":"x","labels":[4,"$p2","$p1"],"projectId":"$p3"}`)
	if got := dependencies(a); !slices.Equal(got, []string{"p2", "p1", "p3"}) {
		t.Fatalf("dependencies = %v", got)
	}
	resolved, err := resolveRefs(json.RawMessage(`{"labels":[4,"$p2"],"projectId":"$p3","name":"$p9 is a name"}`), map[string]int{"p2": 11, "p3": 12})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Labels    []int  `json:"labels"`
		ProjectID int    `json:"projectId"`
		Name      string `json:"name"`
	}
	if err := json.Unmarshal(resolved, &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Labels, []int{4, 11}) || out.ProjectID != 12 || out.Name != "$p9 is a name" {
		t.Fatalf("resolved = %s", resolved)
	}
	if _, err := resolveRefs(json.RawMessage(`{"projectId":"$p5"}`), map[string]int{}); err == nil {
		t.Fatal("a reference to an action that was not applied must fail")
	}
}

func TestCreatedID(t *testing.T) {
	for body, want := range map[string]int{
		`{"res":42}`:                   42,
		`{"res":{"id":43,"name":"x"}}`: 43,
		`{"id":44}`:                    44,
	} {
		if got, ok := createdID([]byte(body)); !ok || got != want {
			t.Errorf("createdID(%s) = %d, %v", body, got, ok)
		}
	}
	if _, ok := createdID([]byte(`{"res":"ok"}`)); ok {
		t.Error("no id must be found in a plain message")
	}
}

func TestInverseChoreUpdate(t *testing.T) {
	current := args(t, `{"id":3,"name":"Vacuum","nextDueDate":"2026-12-18T18:00:00Z","priority":0,
		"labelsV2":[{"id":1,"name":"Home"}],"assignees":[{"userId":7},{"userId":9}],"assignedTo":7}`)
	given := args(t, `{"id":3,"dueDate":"2026-12-20T18:00:00Z","priority":2,"labels":[1,2],"assignees":[9],"projectId":5}`)
	var out map[string]any
	if err := json.Unmarshal(inverseChoreUpdate(3, given, current), &out); err != nil {
		t.Fatal(err)
	}
	if out["dueDate"] != "2026-12-18T18:00:00Z" || out["priority"] != float64(0) || out["projectId"] != nil {
		t.Fatalf("inverse = %v", out)
	}
	if _, ok := out["projectId"]; !ok {
		t.Fatal("projectId must be cleared on undo")
	}
	if labels := out["labels"].([]any); len(labels) != 1 || labels[0] != float64(1) {
		t.Fatalf("labels = %v", out["labels"])
	}
	if assignees := out["assignees"].([]any); len(assignees) != 2 {
		t.Fatalf("assignees = %v", out["assignees"])
	}
	if _, ok := out["name"]; ok {
		t.Fatal("fields that were not changed must not be in the undo")
	}
}

func TestUsageCounter(t *testing.T) {
	u := newUsageCounter()
	day := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if !u.take(1, 2, day) || !u.take(1, 2, day) || u.take(1, 2, day) {
		t.Fatal("the third request of the day must be refused")
	}
	if !u.take(2, 2, day) {
		t.Fatal("limits are per user")
	}
	if !u.take(1, 2, day.Add(24*time.Hour)) {
		t.Fatal("the limit resets the next day")
	}
	if !u.take(1, 0, day) {
		t.Fatal("0 means no limit")
	}
}

func TestMergeTurns(t *testing.T) {
	got := mergeTurns([]Turn{
		{Role: "assistant", Text: "Hi"}, {Role: "user", Text: "a"}, {Role: "user", Text: "b"},
		{Role: "assistant", Text: ""}, {Role: "assistant", Text: "c"}, {Role: "system", Text: "x"},
	})
	want := []Turn{{Role: "user", Text: "a\n\nb"}, {Role: "assistant", Text: "c"}}
	if !slices.Equal(got, want) {
		t.Fatalf("mergeTurns = %v", got)
	}
}

func TestBuildTools(t *testing.T) {
	tools := buildTools()
	byName := map[string]ToolDef{}
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"delete_chore", "delete_label", "set_thing_state", "create_filter"} {
		if _, ok := byName[name]; ok {
			t.Errorf("%s must not be offered to the model", name)
		}
	}
	for _, name := range append(slices.Clone(readTools), "create_chore", "update_chore", "get_workload", "list_circle_members") {
		if _, ok := byName[name]; !ok {
			t.Errorf("%s is missing", name)
		}
	}
	create := byName["create_chore"]
	if !slices.Contains(create.Schema["required"].([]string), "summary") {
		t.Error("proposals must require a summary")
	}
	if !strings.HasPrefix(create.Description, "Propose to the user") {
		t.Error("proposal tools must say they only propose")
	}
	labels := create.Schema["properties"].(map[string]any)["labels"].(map[string]any)
	if items := labels["items"].(map[string]any); !slices.Equal(items["type"].([]string), []string{"integer", "string"}) {
		t.Errorf("labels must accept references, got %v", items)
	}
}

func TestComputeWorkload(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	ptr := func(i int) *int { return &i }
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	people := []memberView{{UserID: 1, Name: "Sara"}, {UserID: 2, Name: "Ali"}}
	chores := []choreRecord{
		{ID: 1, IsActive: true, AssignedTo: ptr(1), NextDueDate: at(-time.Hour)},
		{ID: 2, IsActive: true, AssignedTo: ptr(1), NextDueDate: at(48 * time.Hour)},
		{ID: 3, IsActive: true, AssignedTo: ptr(2), NextDueDate: at(30 * 24 * time.Hour)},
		{ID: 4, IsActive: true},
		{ID: 5, IsActive: false, AssignedTo: ptr(2)},
	}
	history := []historyRecord{
		{CompletedBy: 1, Status: 1, PerformedAt: at(-time.Hour), Points: ptr(5)},
		{CompletedBy: 1, Status: 1, PerformedAt: at(-48 * time.Hour)},
		{CompletedBy: 1, Status: 1, PerformedAt: at(-72 * time.Hour)},
		{CompletedBy: 2, Status: 1, PerformedAt: at(-time.Hour)},
		{CompletedBy: 2, Status: 2, PerformedAt: at(-time.Hour)},
		{CompletedBy: 2, Status: 1, PerformedAt: at(-40 * 24 * time.Hour)},
	}
	w := computeWorkload(people, chores, history, now)
	sara, ali := w.Members[0], w.Members[1]
	if sara.ActiveAssigned != 2 || sara.Overdue != 1 || sara.DueNext7Days != 1 || sara.CompletedLast30 != 3 || sara.PointsLast30 != 5 || sara.SharePctCompleted != 75 {
		t.Errorf("sara = %+v", sara)
	}
	if ali.ActiveAssigned != 1 || ali.CompletedLast30 != 1 || ali.SharePctCompleted != 25 {
		t.Errorf("ali = %+v", ali)
	}
	if w.Unassigned != 1 {
		t.Errorf("unassigned = %d", w.Unassigned)
	}
}

// TestOpenAICompatibleToolLoop runs a turn against a stub server that asks
// for a tool and then answers.
func TestOpenAICompatibleToolLoop(t *testing.T) {
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		requests = append(requests, body)
		if len(requests) == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
				"tool_calls":[{"id":"c1","type":"function","function":{"name":"create_label","arguments":"{\"name\":\"Garden\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":" Done! "}}]}`))
	}))
	defer server.Close()

	p := newOpenAICompatible("k", server.URL+"/v1/")
	var calls []ToolCall
	reply, err := p.Run(context.Background(), Request{
		Model: "m", System: "sys", Turns: []Turn{{Role: "user", Text: "hi"}},
		Tools: []ToolDef{{Name: "create_label", Schema: map[string]any{"type": "object"}}}, MaxRounds: 3,
	}, func(_ context.Context, call ToolCall) ToolOutput {
		calls = append(calls, call)
		return ToolOutput{Text: "proposed"}
	})
	if err != nil {
		t.Fatal(err)
	}
	if reply != "Done!" || len(calls) != 1 || calls[0].Name != "create_label" || string(calls[0].Input) != `{"name":"Garden"}` {
		t.Fatalf("reply %q, calls %+v", reply, calls)
	}
	second := requests[1]["messages"].([]any)
	if len(second) != 4 {
		t.Fatalf("second request has %d messages, want system, user, assistant and tool", len(second))
	}
	tool := second[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "c1" || tool["content"] != "proposed" {
		t.Fatalf("tool message = %v", tool)
	}
}

func TestOpenAICompatibleStopsAfterMaxRounds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"list_labels","arguments":"{}"}}]}}]}`))
	}))
	defer server.Close()
	p := newOpenAICompatible("", server.URL)
	_, err := p.Run(context.Background(), Request{Model: "m", Turns: []Turn{{Role: "user", Text: "hi"}}, MaxRounds: 2},
		func(context.Context, ToolCall) ToolOutput { return ToolOutput{Text: "[]"} })
	if err != ErrTooManyRounds {
		t.Fatalf("err = %v", err)
	}
}

// TestClaudeToolLoop checks what the Claude provider sends, against a stub of
// the Messages API: one tool round, then an answer.
func TestClaudeToolLoop(t *testing.T) {
	var bodies []map[string]any
	var betas []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		betas = append(betas, r.Header.Get("anthropic-beta"))
		w.Header().Set("Content-Type", "application/json")
		if len(bodies) == 1 {
			_, _ = w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"tool_use",
				"content":[{"type":"text","text":"Let me look."},{"type":"tool_use","id":"tu1","name":"list_labels","input":{}}],
				"usage":{"input_tokens":1,"output_tokens":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"m2","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"end_turn",
			"content":[{"type":"text","text":"You have no labels yet."}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer server.Close()

	p := newClaude("test-key", server.URL)
	p.fallbacks = true // as on the first-party API
	reply, err := p.Run(context.Background(), Request{
		Model: "claude-sonnet-5-5", System: "sys",
		Turns: []Turn{{Role: "user", Text: "labels?"}},
		Tools: []ToolDef{{Name: "list_labels", Description: "List labels", Schema: map[string]any{
			"type": "object", "properties": map[string]any{}, "additionalProperties": false,
		}}},
		MaxRounds: 3,
	}, func(_ context.Context, call ToolCall) ToolOutput {
		if call.Name != "list_labels" || call.ID != "tu1" {
			t.Errorf("unexpected call %+v", call)
		}
		return ToolOutput{Text: "[]"}
	})
	if err != nil {
		t.Fatal(err)
	}
	if reply != "You have no labels yet." {
		t.Fatalf("the reply must be the final answer, got %q", reply)
	}
	first := bodies[0]
	if first["model"] != "claude-sonnet-5-5" || first["fallbacks"] != "default" || !strings.Contains(betas[0], "server-side-fallback-2026-07-01") {
		t.Errorf("model/fallbacks: %v %v %q", first["model"], first["fallbacks"], betas[0])
	}
	if effort := first["output_config"].(map[string]any)["effort"]; effort != "medium" {
		t.Errorf("effort = %v", effort)
	}
	system := first["system"].([]any)[0].(map[string]any)
	if system["cache_control"] == nil {
		t.Error("the system prompt must be cached")
	}
	tool := first["tools"].([]any)[0].(map[string]any)
	schema := tool["input_schema"].(map[string]any)
	if schema["type"] != "object" || schema["additionalProperties"] != false {
		t.Errorf("input_schema = %v", schema)
	}
	second := bodies[1]["messages"].([]any)
	if len(second) != 3 {
		t.Fatalf("second request has %d messages, want user, assistant, tool results", len(second))
	}
	result := second[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if result["type"] != "tool_result" || result["tool_use_id"] != "tu1" {
		t.Errorf("tool result = %v", result)
	}
}

func TestClaudeHaikuHasNoFallbacks(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5","stop_reason":"end_turn",
			"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer server.Close()
	p := newClaude("k", server.URL)
	p.fallbacks = true
	if _, err := p.Run(context.Background(), Request{Model: "claude-haiku-5-5", Fast: true, System: "s",
		Turns: []Turn{{Role: "user", Text: "x"}}, MaxRounds: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["fallbacks"]; ok {
		t.Error("Haiku requests must not ask for fallbacks")
	}
	if body["output_config"].(map[string]any)["effort"] != "low" {
		t.Error("fast requests use low effort")
	}
}
