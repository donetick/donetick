package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"donetick.com/core/config"
	auth "donetick.com/core/internal/auth"
	"donetick.com/core/internal/mcp"
	uRepo "donetick.com/core/internal/user/repo"
	"donetick.com/core/logging"
	"github.com/gin-gonic/gin"
)

const (
	// hostedDailyLimit caps requests per user per day on donetick.com when
	// the configuration sets no limit.
	hostedDailyLimit = 100
	maxTurns         = 40
	maxTurnChars     = 20000
	maxApplyActions  = 50
	chatTimeout      = 3 * time.Minute
)

type plusChecker interface {
	IsPlusMember(ctx context.Context, userID int) (bool, error)
}

// Handler serves /api/v1/assistant.
type Handler struct {
	provider   Provider
	chatModel  string
	fastModel  string
	maxRounds  int
	dailyLimit int
	tools      []ToolDef
	runner     *mcp.Handler
	users      plusChecker
	usage      *usageCounter
}

func NewHandler(cfg *config.Config, runner *mcp.Handler, users *uRepo.UserRepository) *Handler {
	return newHandler(cfg.Assistant, cfg.IsDoneTickDotCom, runner, users)
}

func newHandler(cfg config.AssistantConfig, hosted bool, runner *mcp.Handler, users plusChecker) *Handler {
	h := &Handler{
		maxRounds:  cfg.MaxToolRounds,
		dailyLimit: cfg.DailyLimit,
		tools:      buildTools(),
		runner:     runner,
		users:      users,
		usage:      newUsageCounter(),
	}
	if h.maxRounds <= 0 {
		h.maxRounds = 10
	}
	if h.dailyLimit == 0 && hosted {
		h.dailyLimit = hostedDailyLimit
	}
	if !cfg.Enabled {
		return h
	}
	switch strings.ToLower(cfg.Provider) {
	case "", "anthropic", "claude":
		if cfg.APIKey == "" && os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" {
			logging.DefaultLogger().Warnw("assistant: enabled but no Anthropic API key is configured; set assistant.api_key")
			return h
		}
		h.provider = newClaude(cfg.APIKey, cfg.BaseURL)
		h.chatModel, h.fastModel = defaultClaudeChatModel, defaultClaudeFastModel
	case "openai", "openai-compatible", "ollama":
		h.provider = newOpenAICompatible(cfg.APIKey, cfg.BaseURL)
	default:
		logging.DefaultLogger().Warnw("assistant: unknown provider; the assistant stays off", "provider", cfg.Provider)
		return h
	}
	if cfg.ChatModel != "" {
		h.chatModel = cfg.ChatModel
	}
	if cfg.FastModel != "" {
		h.fastModel = cfg.FastModel
	}
	if h.fastModel == "" {
		h.fastModel = h.chatModel
	}
	if h.chatModel == "" {
		logging.DefaultLogger().Warnw("assistant: set assistant.chat_model for this provider; the assistant stays off")
		h.provider = nil
	}
	return h
}

func (h *Handler) enabled() bool { return h.provider != nil }

// Routes registers the assistant's endpoints.
func Routes(r *gin.Engine, h *Handler, multiAuth *auth.MultiAuthMiddleware) {
	group := r.Group("api/v1/assistant")
	group.Use(multiAuth.MiddlewareFunc())
	{
		group.GET("/status", h.status)
		group.POST("/chat", h.chat)
		group.POST("/apply", h.apply)
	}
}

func (h *Handler) status(c *gin.Context) {
	user, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
		return
	}
	plus, _ := h.users.IsPlusMember(c.Request.Context(), user.ID)
	res := gin.H{
		"enabled":    h.enabled(),
		"plus":       plus,
		"dailyLimit": h.dailyLimit,
		"usedToday":  h.usage.used(user.ID, time.Now()),
	}
	if h.enabled() {
		res["provider"] = h.provider.Name()
	}
	c.JSON(http.StatusOK, gin.H{"res": res})
}

// gate checks everything that must hold before the assistant does any work.
func (h *Handler) gate(c *gin.Context) (int, bool) {
	user, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
		return 0, false
	}
	if !h.enabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "assistant_unavailable"})
		return 0, false
	}
	plus, err := h.users.IsPlusMember(c.Request.Context(), user.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to check your plan"})
		return 0, false
	}
	if !plus {
		c.JSON(http.StatusPaymentRequired, gin.H{"error": "plus_required"})
		return 0, false
	}
	return user.ID, true
}

type chatRequest struct {
	Messages      []Turn `json:"messages"`
	Mode          string `json:"mode"`
	Trusted       bool   `json:"trusted"`
	Timezone      string `json:"timezone"`
	FocusChoreIDs []int  `json:"focusChoreIds"`
}

func (h *Handler) chat(c *gin.Context) {
	userID, ok := h.gate(c)
	if !ok {
		return
	}
	var req chatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}
	if len(req.Messages) == 0 || req.Messages[len(req.Messages)-1].Role != "user" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "The last message must be the user's"})
		return
	}
	if len(req.Messages) > maxTurns {
		req.Messages = req.Messages[len(req.Messages)-maxTurns:]
	}
	for i := range req.Messages {
		if len(req.Messages[i].Text) > maxTurnChars {
			req.Messages[i].Text = req.Messages[i].Text[:maxTurnChars]
		}
	}
	// A turn with several tool rounds takes far longer than the server's
	// write timeout, which is set for ordinary API calls.
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(chatTimeout + 30*time.Second))
	if !h.usage.take(userID, h.dailyLimit, time.Now()) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "daily_limit"})
		return
	}

	user, _ := auth.CurrentUser(c)
	location, err := time.LoadLocation(req.Timezone)
	if err != nil || req.Timezone == "" {
		location = time.UTC
	}
	name := user.DisplayName
	if name == "" {
		name = user.Username
	}
	turns := slices.Clone(req.Messages)
	last := &turns[len(turns)-1]
	last.Text = contextNote(promptContext{
		Now: time.Now(), Location: location, UserID: userID, UserName: name,
		Mode: req.Mode, FocusChores: req.FocusChoreIDs, Trusted: req.Trusted,
	}) + "\nThe user's message:\n" + last.Text

	model := h.chatModel
	fast := req.Mode == "capture"
	if fast {
		model = h.fastModel
	}

	turn := &turnState{h: h, c: c, userID: userID}
	ctx, cancel := context.WithTimeout(c.Request.Context(), chatTimeout)
	defer cancel()
	reply, err := h.provider.Run(ctx, Request{
		Model:     model,
		Fast:      fast,
		System:    systemPrompt(),
		Turns:     turns,
		Tools:     h.tools,
		MaxRounds: h.maxRounds,
	}, turn.execute)
	switch {
	case errors.Is(err, ErrRefused):
		reply = "Sorry, I can't help with that one."
	case errors.Is(err, ErrTooManyRounds) && len(turn.actions) > 0:
		reply = "Here is what I have so far."
	case err != nil:
		logging.FromContext(c).Errorw("assistant: chat failed", "provider", h.provider.Name(), "error", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "provider_error"})
		return
	}

	if req.Trusted {
		h.applyTrusted(c, userID, turn.actions)
	}
	if turn.actions == nil {
		turn.actions = []*Action{}
	}
	c.JSON(http.StatusOK, gin.H{"res": gin.H{"reply": reply, "actions": turn.actions}})
}

// turnState collects what the model proposes during one turn.
type turnState struct {
	h       *Handler
	c       *gin.Context
	userID  int
	mu      sync.Mutex
	actions []*Action
}

func (t *turnState) execute(_ context.Context, call ToolCall) ToolOutput {
	switch {
	case call.Name == "list_circle_members":
		body, err := t.h.runner.Get(t.c, "/api/v1/circles/members")
		if err != nil {
			return ToolOutput{Text: err.Error(), IsError: true}
		}
		people, err := members(body)
		if err != nil {
			return ToolOutput{Text: string(body)}
		}
		out, _ := json.Marshal(people)
		return ToolOutput{Text: string(out)}
	case call.Name == "get_workload":
		return t.workload()
	case slices.Contains(readTools, call.Name):
		result, err := t.h.runner.RunTool(t.c, t.userID, call.Name, call.Input)
		if err != nil {
			logging.FromContext(t.c).Errorw("assistant: tool failed", "tool", call.Name, "error", err)
			return ToolOutput{Text: "Internal error", IsError: true}
		}
		if call.Name == "list_chores" && !result.IsError {
			return ToolOutput{Text: slimChores(unwrapRes(result.Body))}
		}
		return ToolOutput{Text: result.Text, IsError: result.IsError}
	case slices.Contains(proposalTools, call.Name):
		return t.propose(call)
	}
	return ToolOutput{Text: "Unknown tool " + call.Name, IsError: true}
}

func (t *turnState) propose(call ToolCall) ToolOutput {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(call.Input, &args); err != nil || args == nil {
		return ToolOutput{Text: "The arguments must be a JSON object.", IsError: true}
	}
	var summary string
	_ = json.Unmarshal(args["summary"], &summary)
	delete(args, "summary")
	if strings.TrimSpace(summary) == "" {
		return ToolOutput{Text: "summary is required: one short sentence for the user describing this change.", IsError: true}
	}
	raw, _ := json.Marshal(args)

	t.mu.Lock()
	defer t.mu.Unlock()
	id := "p" + strconv.Itoa(len(t.actions)+1)
	deps := dependencies(args)
	for _, d := range deps {
		if !slices.ContainsFunc(t.actions, func(a *Action) bool { return a.ID == d }) {
			return ToolOutput{Text: fmt.Sprintf("There is no proposed action %s to refer to.", d), IsError: true}
		}
	}
	t.actions = append(t.actions, &Action{
		ID: id, Tool: call.Name, Args: raw, Summary: summary,
		Risk: classify(call.Name, args, t.userID), DependsOn: deps, Status: statusProposed,
	})
	return ToolOutput{Text: fmt.Sprintf(`Proposed to the user as action %s; nothing has changed yet. To refer to what it creates in another proposal, use "$%s".`, id, id)}
}

func (t *turnState) workload() ToolOutput {
	fail := func(err error) ToolOutput { return ToolOutput{Text: err.Error(), IsError: true} }
	body, err := t.h.runner.Get(t.c, "/api/v1/circles/members")
	if err != nil {
		return fail(err)
	}
	people, err := members(body)
	if err != nil {
		return fail(errors.New("could not read the circle's members"))
	}
	body, err = t.h.runner.Get(t.c, "/api/v1/chores/")
	if err != nil {
		return fail(err)
	}
	var chores []choreRecord
	if err := json.Unmarshal(body, &chores); err != nil {
		return fail(errors.New("could not read the chores"))
	}
	body, err = t.h.runner.Get(t.c, "/api/v1/chores/history?limit=30&members=true")
	if err != nil {
		return fail(err)
	}
	var history []historyRecord
	_ = json.Unmarshal(body, &history)
	out, _ := json.Marshal(computeWorkload(people, chores, history, time.Now()))
	return ToolOutput{Text: string(out)}
}

func unwrapRes(body []byte) []byte {
	var envelope struct {
		Res json.RawMessage `json:"res"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Res != nil {
		return envelope.Res
	}
	return body
}

// applyTrusted applies the low-risk actions of a turn right away. An action
// that depends on one that was not applied stays a proposal.
func (h *Handler) applyTrusted(c *gin.Context, userID int, actions []*Action) {
	created := map[string]int{}
	for _, a := range actions {
		if a.Risk != riskLow {
			continue
		}
		ready := true
		for _, d := range a.DependsOn {
			if _, ok := created[d]; !ok {
				ready = false
			}
		}
		if !ready {
			continue
		}
		result := h.run(c, userID, applyItem{ID: a.ID, Tool: a.Tool, Args: a.Args}, created, false)
		if result.OK {
			a.Status = statusApplied
			a.Undo = result.Undo
			a.CreatedID = result.CreatedID
		}
		// A failure stays a proposal so the user can see and retry it.
	}
}

type applyItem struct {
	ID   string          `json:"id"`
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

type applyRequest struct {
	Actions []applyItem `json:"actions"`
	Undo    bool        `json:"undo"`
	// Refs are the ids that actions of the same proposal, applied in an
	// earlier request, created: {"p1": 12}.
	Refs map[string]int `json:"refs"`
}

type applyResult struct {
	ID        string     `json:"id"`
	OK        bool       `json:"ok"`
	Error     string     `json:"error,omitempty"`
	CreatedID int        `json:"createdId,omitempty"`
	Undo      []UndoStep `json:"undo,omitempty"`
}

func (h *Handler) apply(c *gin.Context) {
	userID, ok := h.gate(c)
	if !ok {
		return
	}
	var req applyRequest
	if err := c.ShouldBindJSON(&req); err != nil || len(req.Actions) == 0 || len(req.Actions) > maxApplyActions {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}
	created := map[string]int{}
	for ref, id := range req.Refs {
		if refPattern.MatchString("$"+ref) && id > 0 {
			created[ref] = id
		}
	}
	results := make([]applyResult, 0, len(req.Actions))
	for _, item := range req.Actions {
		results = append(results, h.run(c, userID, item, created, req.Undo))
	}
	c.JSON(http.StatusOK, gin.H{"res": gin.H{"results": results}})
}

// run applies one action and works out how to undo it.
func (h *Handler) run(c *gin.Context, userID int, item applyItem, created map[string]int, undo bool) applyResult {
	result := applyResult{ID: item.ID}
	allowed := proposalTools
	if undo {
		allowed = undoTools
	}
	if !slices.Contains(allowed, item.Tool) {
		result.Error = "This action is not allowed here."
		return result
	}
	args, err := resolveRefs(item.Args, created)
	if err != nil {
		result.Error = "Not applied: " + err.Error()
		return result
	}
	var given map[string]json.RawMessage
	_ = json.Unmarshal(args, &given)
	delete(given, "summary")
	args, _ = json.Marshal(given)

	// Read what an update will overwrite first, so it can be put back.
	var before map[string]json.RawMessage
	var id int
	if raw, ok := given["id"]; ok {
		_ = json.Unmarshal(raw, &id)
	}
	if !undo && item.Tool == "update_chore" && id > 0 {
		if body, err := h.runner.Get(c, fmt.Sprintf("/api/v1/chores/%d", id)); err == nil {
			_ = json.Unmarshal(body, &before)
		}
	}

	out, err := h.runner.RunTool(c, userID, item.Tool, args)
	if err != nil {
		logging.FromContext(c).Errorw("assistant: apply failed", "tool", item.Tool, "error", err)
		result.Error = "Something went wrong. Please try again."
		return result
	}
	if out.IsError {
		result.Error = out.Text
		return result
	}
	result.OK = true
	if undo {
		return result
	}

	step := func(tool string, args any) {
		raw, _ := json.Marshal(args)
		result.Undo = append(result.Undo, UndoStep{Tool: tool, Args: raw})
	}
	switch item.Tool {
	case "create_chore", "create_label", "create_project":
		if newID, ok := createdID(out.Body); ok {
			result.CreatedID = newID
			if item.ID != "" {
				created[item.ID] = newID
			}
			step(strings.Replace(item.Tool, "create_", "delete_", 1), map[string]int{"id": newID})
		}
	case "update_chore":
		if before != nil {
			result.Undo = append(result.Undo, UndoStep{Tool: "update_chore", Args: inverseChoreUpdate(id, given, before)})
		}
	case "archive_chore":
		step("unarchive_chore", map[string]int{"id": id})
	}
	return result
}

// usageCounter counts assistant requests per user per UTC day.
type usageCounter struct {
	mu    sync.Mutex
	day   string
	count map[int]int
}

func newUsageCounter() *usageCounter { return &usageCounter{count: map[int]int{}} }

func (u *usageCounter) roll(now time.Time) {
	if day := now.UTC().Format(time.DateOnly); day != u.day {
		u.day = day
		u.count = map[int]int{}
	}
}

func (u *usageCounter) used(userID int, now time.Time) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.roll(now)
	return u.count[userID]
}

// take counts a request, unless the user is at the limit; 0 is no limit.
func (u *usageCounter) take(userID, limit int, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.roll(now)
	if limit > 0 && u.count[userID] >= limit {
		return false
	}
	u.count[userID]++
	return true
}
