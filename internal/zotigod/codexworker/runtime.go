package codexworker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/core/protocol"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/skills"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type Runtime struct {
	mainState               *prompt.UserContextState
	firstTextMS             *int64
	turnRuntime             zotigosession.DisplayRuntime
	cfg                     Config
	store                   zotigosession.Store
	writer                  *workerbase.Writer
	app                     codexapp.RPC
	threadID                string
	activeTurnID            string
	commandSequence         uint64
	messagePending          bool
	turnStarted             time.Time
	turnModel               string
	turnUsage               protocol.Usage
	totalUsage              protocol.Usage
	hasTotalUsage           bool
	childTurn               string
	messages                map[string]string
	messageOrder            []string
	displayItems            map[string]codexActiveDisplayItem
	activities              activityTracker
	toolLog                 toolLogIndex
	toolNames               map[string]string
	toolArguments           map[string]string
	toolNativeNames         map[string]string
	toolOrder               []string
	subagentCalls           subagentCalls
	lateSubagents           map[string]subagentCalls
	hooks                   workerbase.HookDispatcher
	skills                  *skills.SkillManager
	skillTempDir            string
	skillPaths              map[string]string
	interactions            map[string]codexPendingInteraction
	approvals               map[string]codexPendingApproval
	runtimeToolResults      <-chan wire.RuntimeToolResult
	activeRequestContext    *protocol.RequestContext
	background              map[string]*backgroundCommand
	backgroundReported      []wire.BackgroundTerminal
	backgroundReportPending bool
	idleDeferred            bool
}

// RuntimeForTest carries the parts NewRuntimeForTest assembles.
type RuntimeForTest struct {
	Config       Config
	Store        zotigosession.Store
	Writer       *workerbase.Writer
	ThreadID     string
	ActiveTurnID string
	Messages     map[string]string
}

// NewRuntimeForTest builds a Runtime from already-constructed parts, without a
// Codex app server or a daemon connection. Test-only: daemon tests in
// internal/zotigod use it to drive the bridge against the real handler.
func NewRuntimeForTest(parts RuntimeForTest) *Runtime {
	return &Runtime{
		cfg:          parts.Config,
		store:        parts.Store,
		writer:       parts.Writer,
		threadID:     parts.ThreadID,
		activeTurnID: parts.ActiveTurnID,
		messages:     parts.Messages,
	}
}

// ActiveDisplayItemCountForTest reports how many display items the runtime is
// tracking for the active turn. Test-only. The map is not guarded by a lock:
// like every other access to it, this must run on the goroutine that drives
// the runtime.
func (r *Runtime) ActiveDisplayItemCountForTest() int {
	return len(r.displayItems)
}

type codexActiveDisplayItem struct {
	partType      string
	beforeInputID string
}

func (r *Runtime) trackDisplayItem(id, partType string) {
	if r.displayItems == nil {
		r.displayItems = make(map[string]codexActiveDisplayItem)
	}
	if _, exists := r.displayItems[id]; !exists {
		r.displayItems[id] = codexActiveDisplayItem{partType: partType}
	}
}

type codexPendingInteraction struct {
	request wire.InteractionRequest
	rpcID   json.RawMessage
}

type codexPendingApproval struct {
	request     sessionlog.ApprovalRequest
	rpcID       json.RawMessage
	kind        codexApprovalKind
	permissions json.RawMessage
	approve     string
	deny        string
}

type codexApprovalKind string

const (
	codexApprovalDecision    codexApprovalKind = "decision"
	codexApprovalPermissions codexApprovalKind = "permissions"
)

type codexApprovalRequestParams struct {
	ThreadID               string            `json:"threadId"`
	TurnID                 string            `json:"turnId"`
	ItemID                 string            `json:"itemId"`
	ApprovalID             string            `json:"approvalId"`
	Kind                   string            `json:"kind"`
	EnvironmentID          string            `json:"environmentId"`
	Reason                 string            `json:"reason"`
	Command                string            `json:"command"`
	CWD                    string            `json:"cwd"`
	GrantRoot              string            `json:"grantRoot"`
	NetworkApprovalContext json.RawMessage   `json:"networkApprovalContext"`
	AdditionalPermissions  json.RawMessage   `json:"additionalPermissions"`
	AvailableDecisions     []json.RawMessage `json:"availableDecisions"`
	Permissions            json.RawMessage   `json:"permissions"`
}

type asyncUserInputQuestion struct {
	Title   string   `json:"title"`
	Options []string `json:"options"`
}

type ThreadItem struct {
	activityArgs     map[string]string
	Questions        []asyncUserInputQuestion `json:"questions,omitempty"`
	ID               string                   `json:"id"`
	ClientID         *string                  `json:"clientId,omitempty"`
	Type             string                   `json:"type"`
	Text             string                   `json:"text,omitempty"`
	Summary          []string                 `json:"summary,omitempty"`
	Content          any                      `json:"content,omitempty"`
	Command          string                   `json:"command,omitempty"`
	CWD              string                   `json:"cwd,omitempty"`
	CommandActions   []CommandAction          `json:"commandActions,omitempty"`
	AggregatedOutput *string                  `json:"aggregatedOutput,omitempty"`
	ExitCode         *int                     `json:"exitCode,omitempty"`
	DurationMS       *int64                   `json:"durationMs,omitempty"`
	Changes          any                      `json:"changes,omitempty"`
	Status           string                   `json:"status,omitempty"`
	Server           string                   `json:"server,omitempty"`
	Namespace        *string                  `json:"namespace,omitempty"`
	Tool             string                   `json:"tool,omitempty"`
	Arguments        any                      `json:"arguments,omitempty"`
	Result           any                      `json:"result,omitempty"`
	RevisedPrompt    *string                  `json:"revisedPrompt,omitempty"`
	SavedPath        *string                  `json:"savedPath,omitempty"`
	Error            *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
	ContentItems      any                   `json:"contentItems,omitempty"`
	Success           *bool                 `json:"success,omitempty"`
	Prompt            *string               `json:"prompt,omitempty"`
	Model             *string               `json:"model,omitempty"`
	ReasoningEffort   *string               `json:"reasoningEffort,omitempty"`
	Kind              string                `json:"kind,omitempty"`
	AgentThreadID     string                `json:"agentThreadId,omitempty"`
	AgentPath         string                `json:"agentPath,omitempty"`
	ReceiverThreadIDs []string              `json:"receiverThreadIds,omitempty"`
	AgentsStates      map[string]AgentState `json:"agentsStates,omitempty"`
}

type AgentState struct {
	Status  string  `json:"status"`
	Message *string `json:"message,omitempty"`
}

type CommandAction struct {
	Type    string  `json:"type"`
	Command string  `json:"command,omitempty"`
	Name    string  `json:"name,omitempty"`
	Path    *string `json:"path,omitempty"`
	Query   *string `json:"query,omitempty"`
}

type codexItemNotification struct {
	ThreadID string     `json:"threadId"`
	TurnID   string     `json:"turnId"`
	Item     ThreadItem `json:"item"`
}

func (r *Runtime) restoreOpenTurn(items []zotigosession.DisplayItem) {
	r.activeTurnID, r.turnStarted = sessionlog.LastOpenTurn(items)
	if r.activeTurnID == "" {
		return
	}
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if item.Type == zotigosession.DisplayItemTurnStarted && item.Turn != nil && item.Turn.ID == r.activeTurnID && item.Turn.Runtime != nil {
			r.turnRuntime = *item.Turn.Runtime
			r.turnModel = r.turnRuntime.Model
			return
		}
	}
}

func (r *Runtime) Close() error {
	if r == nil || r.activeTurnID == "" {
		return nil
	}
	turnID := r.activeTurnID
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var response any
	interruptErr := r.app.Call(closeCtx, "turn/interrupt", map[string]any{
		"threadId": r.threadID, "turnId": turnID,
	}, &response)
	for _, itemID := range r.messageOrder {
		if err := r.Append(zotigosession.DisplayItem{
			ID: itemID, Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
			Content: []zotigosession.DisplayContentPart{{Type: string(protocol.ContentTypeText), Text: r.messages[itemID]}},
		}); err != nil {
			return errors.Join(interruptErr, err)
		}
	}
	if err := r.finishActivities(context.Background()); err != nil {
		return errors.Join(interruptErr, err)
	}
	if err := r.finishPendingToolsWithReason("codex worker disconnected"); err != nil {
		return errors.Join(interruptErr, err)
	}
	duration := int64(0)
	if !r.turnStarted.IsZero() {
		duration = time.Since(r.turnStarted).Milliseconds()
	}
	parts := r.addChildUsage()
	runtime := r.turnRuntime
	appendErr := r.Append(zotigosession.DisplayItem{
		Type: zotigosession.DisplayItemTurnInterrupted, Error: "codex worker disconnected",
		Turn: &zotigosession.DisplayTurn{ID: turnID, Status: "interrupted", Runtime: &runtime, FirstTextMS: r.firstTextMS, DurationMS: duration, Usage: &r.turnUsage},
	})
	if appendErr == nil {
		workerbase.DispatchTurnEndHook(r.hooks, r.cfg.SessionID, "codex", r.cfg.WorkingDirectory, turnID, "interrupted", r.turnModel, r.turnUsage)
		workerbase.RecordTurnUsage(r.store, r.cfg.SessionID, "codex", turnID, "interrupted", r.turnModel, "", r.activeRequestContext, r.turnUsage, parts...)
	}
	r.activeTurnID = ""
	r.activeRequestContext = nil
	return errors.Join(interruptErr, appendErr)
}

func (r *Runtime) Append(item zotigosession.DisplayItem) error {
	if item.Type == zotigosession.DisplayItemAssistantMessage {
		item.BeforeInputID = r.displayItems[item.ID].beforeInputID
		for _, part := range item.Content {
			if part.ToolResult != nil {
				item.BeforeInputID = r.displayItems[part.ToolResult.ToolCallID].beforeInputID
				break
			}
		}
	}
	stored, err := r.store.AppendDisplayItem(context.Background(), r.cfg.SessionID, item)
	if err != nil {
		return err
	}
	if r.writer != nil {
		r.writer.SendDisplayItem(stored)
	}
	return nil
}

func (r *Runtime) addChildUsage() []zotigosession.ProfileUsage {
	if r.childTurn != "" && r.childTurn == r.activeTurnID {
		child, parts := sessionlog.ManagedChildBreakdown(sessionlog.StoredItemSource{Store: r.store}, r.cfg.SessionID, r.activeTurnID)
		original := r.turnUsage
		r.turnUsage = r.turnUsage.Add(child)
		r.childTurn = ""
		return append([]zotigosession.ProfileUsage{{Runtime: "codex", Model: r.turnModel, Usage: original}}, parts...)
	}
	return nil
}
