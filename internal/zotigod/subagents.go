package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/channels"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

const (
	maxChildren     = 6
	maxChildRuns    = 64
	childReportPage = 16 << 10
)

type childRuntime interface {
	Run(context.Context, string, *protocol.RequestContext, workerbase.ChildApprover, func(...session.DisplayContentPart)) (string, error)
	Usage() protocol.Usage
	Close()
}

type childOwner struct{ session, generation, turn string }

// A daemon group outlives individual turns and idle parent workers. No child is inserted into the session store or workspace catalog.
type childManager struct {
	service   context.Context
	codex     codexapp.HostProvider
	mu        sync.Mutex
	groups    map[string]*childGroup
	approvals sync.Map // approval ID -> *childApproval
}

type childGroup struct {
	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.Mutex
	approvalGate chan struct{}
	children     map[string]*childAgent
	active       map[*childAgent]bool // Includes cancelled rounds until their runtime has exited.
	receipts     map[string]childReceipt
	receiptTurn  string
	waits        map[childWaitKey]*childWait
}

type childReceipt struct {
	digest string
	result childStatus
}

type childStatus struct {
	Background  bool   `json:"run_in_background,omitempty"`
	ID          string `json:"subagent_id"`
	Name        string `json:"name"`
	Agent       string `json:"agent"`
	Profile     string `json:"profile,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"reasoning_effort,omitempty"`
	Mode        string `json:"mode"`
	Status      string `json:"status"`
	Round       int    `json:"round"`
	WorkDir     string `json:"workdir"`
	TimeoutMS   int    `json:"timeout_ms"`
	ReportPath  string `json:"report_path,omitempty"`
	ReportError string `json:"report_error,omitempty"`
	Report      string `json:"report,omitempty"`
	NextOffset  int    `json:"next_offset,omitempty"`
	Error       string `json:"error,omitempty"`
}

type childAgent struct {
	delivery  *childDelivery
	scope     string
	owner     childOwner
	idleSince time.Time
	workspace string
	root      string
	dirInfo   os.FileInfo
	expanded  bool
	policy    agent.ApprovalPolicy
	prompt    session.PromptConfig
	status    childStatus
	cancel    context.CancelFunc
	inbox     chan childRound
	done      chan struct{}
	released  chan struct{}
}

type childRound struct {
	owner            childOwner
	approveDirectory bool
	callID, message  string
	origin           *protocol.RequestContext
	usage            protocol.Usage
	usageProfile     string
}

type spawnInput struct {
	Background bool   `json:"run_in_background,omitempty"`
	WorkDir    string `json:"workdir"`
	TimeoutMS  *int   `json:"timeout_ms"`
	Name       string `json:"name"`
	Message    string `json:"message"`
	Agent      string `json:"agent"`
	Profile    string `json:"profile"`
	Model      string `json:"model"`
	Effort     string `json:"reasoning_effort"`
	Mode       string `json:"mode"`
}

type waitInput struct {
	ID      string   `json:"subagent_id"`
	IDs     []string `json:"subagent_ids"`
	Timeout *int     `json:"timeout_ms"`
	Offset  int      `json:"offset"`
}

// Channel senders need access to the
// bound conversation, not the owner's cross-session messaging permission.
// Fence admission against configuration changes, but never hold a Channel
// configuration lock while waiting for a report, approval or cancellation.
func (h *handler) authorizedChildTool(ctx context.Context, caller sessionToolCaller, req wire.RuntimeToolRequest) (string, error) {
	if caller.Origin == nil {
		return h.childTool(ctx, caller, req)
	}
	if h.channels == nil {
		return "", errors.New("channel authorization is unavailable")
	}
	access := func(run func(bool) error) error {
		return h.channels.WithSessionToolAccess(ctx, caller.SessionID, caller.Origin, caller.WorkspaceID, false, func(owner bool) error {
			if !owner && caller.Origin.Actor.Role == channels.ActorRoleOwner {
				return errors.New("channel owner authority revoked")
			}
			return run(owner)
		})
	}
	if req.Name == "wait_subagent" || req.Name == "close_subagent" {
		check := func(bool) error { return nil }
		if err := access(check); err != nil {
			return "", err
		}
		result, err := h.childTool(ctx, caller, req)
		if err != nil {
			return "", err
		}
		if err := access(check); err != nil {
			return "", err
		}
		return result, nil
	}
	var result string
	err := access(func(bool) error {
		var err error
		result, err = h.childTool(ctx, caller, req)
		return err
	})
	return result, err
}

func (h *handler) childTool(ctx context.Context, caller sessionToolCaller, req wire.RuntimeToolRequest) (string, error) {
	key := childOwner{caller.SessionID, caller.Generation, caller.TurnID}
	group := h.subagents.group(key.session, req.Name == "spawn_subagent")
	scope := childScope(caller)
	var result any
	var err error
	switch req.Name {
	case "list_subagents":
		if err = decodeSessionToolArguments(req.Arguments, &struct{}{}); err != nil {
			return "", err
		}
		list := []childStatus{}
		if group != nil {
			group.mu.Lock()
			for _, child := range group.children {
				if child.scope != scope {
					continue
				}
				status := child.status
				status.Report = ""
				list = append(list, status)
			}
			group.mu.Unlock()
			sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		}
		result = map[string]any{"subagents": list}
	case "wait_subagent":
		var input waitInput
		if err = decodeSessionToolArguments(req.Arguments, &input); err != nil {
			return "", err
		}
		result, err = group.wait(ctx, input, scope, childWaitKey{key, req.RequestID})
	case "close_subagent":
		var input struct {
			ID string `json:"subagent_id"`
		}
		if err = decodeSessionToolArguments(req.Arguments, &input); err != nil {
			return "", err
		}
		result, err = group.closeChild(ctx, input.ID, scope)
	default:
		// Only admission of a new child round needs to fence settings changes.
		// Never hold this lock while waiting for a running child.
		if caller.SessionID == workerbase.MainSessionID {
			h.main.routingMu.RLock()
			defer h.main.routingMu.RUnlock()
			if !h.mainEnabled() {
				return "", errors.New("main agent is disabled")
			}
		}
		result, err = h.startChildRound(ctx, key, caller, group, req)
	}
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(result)
	return string(data), err
}

var errUnknownChild = errors.New("unknown subagent_id for this session and caller. Use list_subagents to find an active reviewer")

func (g *childGroup) wait(ctx context.Context, in waitInput, scope string, key childWaitKey) (any, error) {
	if g == nil {
		return nil, errUnknownChild
	}
	if in.ID != "" {
		if len(in.IDs) > 0 {
			return nil, errors.New("use subagent_id or subagent_ids, not both")
		}
		in.IDs = []string{in.ID}
	}
	if len(in.IDs) == 0 || len(in.IDs) > maxChildren || in.Offset < 0 || (len(in.IDs) > 1 && in.Offset != 0) {
		return nil, errors.New("invalid subagent_ids or offset")
	}
	timeout := 10000
	if in.Timeout != nil {
		timeout = *in.Timeout
	}
	if timeout < 0 || timeout > 20000 {
		return nil, errors.New("timeout_ms must be 0 to 20000")
	}
	// Wait for the current rounds without holding a workspace, session or
	// manager lock. A timeout returns a snapshot without interrupting any child.
	g.mu.Lock()
	var rounds []<-chan struct{}
	var deliveries []*childDelivery
	for _, id := range in.IDs {
		child := g.children[id]
		if child == nil || child.scope != scope {
			g.mu.Unlock()
			return nil, errUnknownChild
		}
		rounds = append(rounds, child.done)
		if child.delivery != nil {
			deliveries = append(deliveries, child.delivery)
		}
	}
	pending := &childWait{cancelled: make(chan struct{}), deliveries: deliveries}
	if key.request != "" && len(deliveries) > 0 {
		if g.waits == nil {
			g.waits = make(map[childWaitKey]*childWait)
		}
		if g.waits[key] != nil {
			g.mu.Unlock()
			return nil, errors.New("duplicate wait request")
		}
		g.waits[key] = pending
		pending.expiry = time.AfterFunc(30*time.Second, func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.waits[key] == pending {
				g.releaseWait(key, false)
			}
		})
	}
	for _, delivery := range deliveries {
		delivery.waiters++
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if key.request == "" {
			g.releaseDeliveries(pending, true)
		} else if len(pending.returned) == 0 && g.waits[key] == pending {
			g.releaseWait(key, false)
		}
	}()
	timer := time.NewTimer(time.Duration(timeout) * time.Millisecond)
	defer timer.Stop()
wait:
	for _, done := range rounds {
		select {
		case <-done:
		case <-timer.C:
			break wait
		case <-pending.cancelled:
			return nil, context.Canceled
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-g.ctx.Done():
			return nil, g.ctx.Err()
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	select {
	case <-pending.cancelled:
		return nil, context.Canceled
	default:
	}
	var results []childStatus
	for index, id := range in.IDs {
		child := g.children[id]
		if child == nil || child.done != rounds[index] {
			return nil, errUnknownChild
		}
		status := child.status
		if in.Offset > len(status.Report) || !utf8.ValidString(status.Report[in.Offset:]) {
			return nil, errors.New("invalid report offset")
		}
		page := boundedToolText(status.Report[in.Offset:], childReportPage/len(in.IDs))
		if in.Offset+len(page) < len(status.Report) {
			status.NextOffset = in.Offset + len(page)
		}
		status.Report = page
		results = append(results, status)
	}
	// A timeout only consumes results that were actually returned. Invalid
	// offsets and cancellation leave all pending notifications untouched.
	for _, id := range in.IDs {
		if delivery := g.children[id].delivery; delivery != nil && delivery.result != nil {
			pending.returned = append(pending.returned, delivery)
		}
	}
	if in.ID != "" {
		return results[0], nil
	}
	return map[string]any{"subagents": results}, nil
}

func (g *childGroup) closeChild(ctx context.Context, id, scope string) (childStatus, error) {
	if g == nil {
		return childStatus{}, errUnknownChild
	}
	g.mu.Lock()
	child := g.children[id]
	if child == nil || child.scope != scope {
		g.mu.Unlock()
		return childStatus{}, errUnknownChild
	}
	if child.delivery != nil {
		child.delivery.notify = nil
	}
	child.delivery = nil
	child.cancel()
	child.idleSince = time.Now()
	child.status.Status = "closed"
	child.status.Report = ""
	status := child.status
	g.mu.Unlock()
	select {
	case <-child.released:
		return status, nil
	case <-ctx.Done():
		return childStatus{}, ctx.Err()
	}
}

func (h *handler) startChildRound(ctx context.Context, key childOwner, caller sessionToolCaller, g *childGroup, req wire.RuntimeToolRequest) (childStatus, error) {
	var zero childStatus
	if g == nil {
		return zero, errUnknownChild
	}
	var input spawnInput
	var id string
	spawn := req.Name == "spawn_subagent"
	if spawn {
		if err := decodeSessionToolArguments(req.Arguments, &input); err != nil {
			return zero, err
		}
		if input.Background && (caller.WorkspaceID == "" || caller.DelegationID != "" || requireLocalUserTurn(caller) != nil) {
			return zero, errors.New("background subagents require a local user turn in a workspace")
		}
		input.Name = strings.TrimSpace(input.Name)
		if input.Mode == "" {
			input.Mode = "read_only"
		}
		if len(input.Name) == 0 || len(input.Name) > 120 || (input.Mode != "read_only" && input.Mode != "workspace_write") {
			return zero, errors.New("expected a name up to 120 bytes and mode read_only or workspace_write")
		}
		if len(input.Model) > 200 || len(input.Profile) > 200 || len(input.Effort) > 32 {
			return zero, errors.New("runtime selection exceeds size limit")
		}
		if input.Agent == "" && input.Profile != "" {
			input.Agent = "zotigo"
		}
	} else {
		var send struct {
			ID      string `json:"subagent_id"`
			Message string `json:"message"`
		}
		if err := decodeSessionToolArguments(req.Arguments, &send); err != nil {
			return zero, err
		}
		input.Message, id = send.Message, send.ID
	}
	if strings.TrimSpace(input.Message) == "" {
		return zero, errors.New("message is required")
	}
	digest := toolDigest(req.Name, string(req.Arguments))
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.receiptTurn != key.turn {
		clear(g.receipts)
		g.receiptTurn = key.turn
	}
	if prev, ok := g.receipts[req.CallID]; ok {
		if digest != prev.digest {
			return zero, sessionlog.ErrCommandIDConflict
		}
		return prev.result, nil
	}
	if len(g.receipts) >= maxChildRuns {
		return zero, errors.New("subagent round budget exhausted for this turn")
	}
	child := g.children[id]
	var runtime Session
	var evict *childAgent
	if spawn {
		if input.Background {
			if err := g.checkReportCapacity(ctx, h.catalog, key.session); err != nil {
				return zero, err
			}
		}
		live := len(g.active)
		scope := childScope(caller)
		for _, other := range g.children {
			if other.status.Status != "completed" {
				continue
			}
			live++
			if other.scope != scope && (other.delivery == nil || other.delivery.notify == nil) && (evict == nil || other.idleSince.Before(evict.idleSince)) {
				evict = other
			}
		}
		if live < maxChildren {
			evict = nil
		} else if evict == nil {
			return zero, errors.New("close an existing subagent before starting another")
		}
		parent := caller.Stored
		runtime = Session{WorkingDirectory: parent.WorkingDirectory, Agent: parent.Agent,
			ProfileName: parent.ProfileName, Model: parent.Model,
			ReasoningEffort: parent.ReasoningEffort, ApprovalPolicy: parent.ApprovalPolicy}
		if runtime.Agent == "" {
			runtime.Agent = "zotigo"
		}
		selection := sessionToolWriteInput{Agent: input.Agent, Profile: input.Profile, Model: input.Model, ReasoningEffort: input.Effort}
		if err := h.selectToolRuntime(ctx, &runtime, selection, runtime.WorkingDirectory); err != nil {
			return zero, err
		}
		dir, info, expanded, err := childDirectory(parent.WorkingDirectory, input.WorkDir)
		if err != nil {
			return zero, err
		}
		timeout := 1800000
		if input.TimeoutMS != nil {
			timeout = *input.TimeoutMS
		}
		if timeout < 1 || timeout > 3600000 {
			return zero, errors.New("timeout_ms must be between 1 and 3600000")
		}
		id = sessionlog.NewID("subagent")
		child = &childAgent{
			scope: childScope(caller), workspace: caller.WorkspaceID, dirInfo: info, expanded: expanded, policy: parent.ApprovalPolicy, prompt: parent.PromptConfig,
			status: childStatus{ID: id, WorkDir: dir, TimeoutMS: timeout, Name: input.Name, Mode: input.Mode, Agent: runtime.Agent,
				Profile: runtime.ProfileName, Model: runtime.Model, Effort: runtime.ReasoningEffort},
			inbox: make(chan childRound, 1), released: make(chan struct{}),
		}
	} else if child == nil || child.scope != childScope(caller) {
		return zero, errUnknownChild
	} else if child.workspace != caller.WorkspaceID || child.policy != caller.Stored.ApprovalPolicy || child.prompt != caller.Stored.PromptConfig {
		return zero, errors.New("parent constraints changed; start a fresh child")
	} else if child.delivery != nil && child.delivery.notify != nil {
		return zero, errors.New("wait for the background report before starting another round")
	} else if child.status.Status != "completed" {
		return zero, fmt.Errorf("cannot message a %s subagent", child.status.Status)
	}
	root := caller.Stored.WorkingDirectory
	if caller.WorkspaceID != "" {
		ws, err := h.catalog.GetWorkspace(ctx, caller.WorkspaceID)
		if err != nil {
			return zero, err
		}
		if ws.Status != workspace.WorkspaceStatusReady {
			return zero, errors.New("parent workspace no longer active")
		}
		root = ws.RootPath
		if caller.Origin != nil && !workspace.PathWithin(root, child.status.WorkDir) {
			return zero, errors.New("channel subagents must stay in the authorized workspace")
		}
	}
	if g.ctx.Err() != nil || !h.workers.Matches(key.session, key.generation) || h.workers.InputStopping(key.session) {
		return zero, errors.New("parent no longer active")
	}
	round := childRound{owner: key, approveDirectory: child.expanded && child.owner.turn != key.turn, callID: req.CallID, message: input.Message, origin: caller.Origin.Clone()}
	status := child.status
	status.Status = "running"
	status.Background = input.Background
	status.Report, status.ReportPath, status.ReportError = "", "", ""
	status.Round++
	if err := h.childDisplay(ctx, key, status, round, true); err != nil {
		return zero, err
	}
	if spawn {
		if evict != nil {
			evict.cancel()
			delete(g.children, evict.status.ID)
		}
		var childCtx context.Context
		childCtx, child.cancel = context.WithCancel(g.ctx)
		child.root = root
		g.children[id] = child
		go h.runChild(childCtx, g, child, runtime)
	}
	child.delivery = nil
	if input.Background {
		child.delivery = &childDelivery{}
		child.delivery.notify = h.backgroundNotifier(caller, key, status, g, child.delivery)
	}
	child.owner = key
	child.idleSince = time.Time{}
	child.status = status
	child.done = make(chan struct{})
	g.receipts[req.CallID] = childReceipt{digest, status}
	if g.active == nil {
		g.active = make(map[*childAgent]bool)
	}
	g.active[child] = true
	child.inbox <- round
	return status, nil
}

// Use the existing subagent timeline. The call ID identifies a single round,
// while subagent_id identifies the retained child across all of its rounds.
func (h *handler) childDisplay(ctx context.Context, key childOwner, status childStatus, round childRound, dispatch bool, content ...session.DisplayContentPart) error {
	info := &session.DisplaySubagent{SubagentID: status.ID, Round: status.Round, ToolCallID: round.callID, WorkDir: status.WorkDir, Name: status.Name, AgentType: status.Agent, Description: boundedToolText(round.message, 300), Status: status.Status}
	// Background rounds settle independently, even if they finish before the parent.
	if !status.Background && round.usage != (protocol.Usage{}) {
		info.Usage = &round.usage
		info.ProfileName = round.usageProfile
		if status.Agent == "codex" {
			info.Model = status.Model
		}
	}
	if info.Status == "closed" {
		info.Status = "interrupted"
	}
	item := session.DisplayItem{ID: sessionlog.NewID("item"), Type: session.DisplayItemAssistantMessage, Role: "assistant", Subagent: info, Error: status.Error, Content: content}
	if dispatch {
		item.ID = sessionlog.NewID("child_start")
	}
	if status.Report != "" {
		text := boundedToolText(status.Report, childReportPage)
		if len(text) < len(status.Report) && status.ReportPath != "" {
			text += "\n\nFull report at " + status.ReportPath
		}
		if status.ReportError != "" {
			text += "\n\nCould not save the full report. " + status.ReportError
		}
		item.Content = []session.DisplayContentPart{{Type: "text", Text: text}}
	}
	_, err := h.items.AppendItemIf(ctx, key.session, item, func(items []session.DisplayItem) error {
		if sessionlog.LastOpenTurnID(items) != key.turn {
			return sessionlog.ErrNoActiveTurn
		}
		if dispatch {
			// Replays after worker replacement cannot use the in-memory
			// receipt map. Never start the same side effects a second time.
			count := 0
			for i := len(items) - 1; i >= 0; i-- {
				prev := items[i]
				if prev.Type == session.DisplayItemTurnStarted {
					break
				}
				if prev.Command != nil && prev.Command.Type == wire.CommandPause && prev.Command.TurnID == key.turn {
					return errors.New("parent turn is stopping")
				}
				if prev.Subagent == nil {
					continue
				}
				if strings.HasPrefix(prev.ID, "child_start_") {
					count++
				}
				if prev.Subagent.ToolCallID == round.callID {
					return errors.New("subagent call already dispatched; cannot replay lost context")
				}
			}
			if count >= maxChildRuns {
				return errors.New("subagent round budget exhausted for this turn")
			}
		}
		return nil
	})
	return err
}

func (h *handler) runChild(ctx context.Context, g *childGroup, child *childAgent, cfg Session) {
	defer func() {
		g.mu.Lock()
		delete(g.active, child)
		close(child.released)
		g.mu.Unlock()
	}()
	var runtime childRuntime
	defer func() {
		if runtime != nil {
			runtime.Close()
		}
	}()
	for {
		var round childRound
		select {
		case <-ctx.Done():
			// A close can race dispatch before this goroutine first runs.
			// Drain that round so waiters and the timeline see its cancellation.
			select {
			case round = <-child.inbox:
			default:
				return
			}
		case round = <-child.inbox:
		}
		g.mu.Lock()
		status := child.status
		g.mu.Unlock()
		key := round.owner
		runCtx, cancel := context.WithTimeout(ctx, time.Duration(status.TimeoutMS)*time.Millisecond)
		approve := h.childApprover(key, g, child, round)
		var err error
		if round.approveDirectory && child.policy != agent.ApprovalPolicyBypass {
			err = approveChildDirectory(runCtx, status, approve)
		}
		if err == nil {
			info, statErr := os.Stat(status.WorkDir)
			if statErr != nil || !os.SameFile(info, child.dirInfo) {
				err = errors.New("subagent working directory changed")
			}
		}
		if runtime == nil && err == nil {
			runtime, err = h.subagents.open(runCtx, cfg, child.prompt, status.Mode, status.WorkDir)
		}
		if err == nil && runCtx.Err() == nil {
			if native, ok := runtime.(*nativeChild); ok {
				round.usageProfile = native.agent.ActiveProfileName()
			}
			before := runtime.Usage()
			status.Report, err = runtime.Run(runCtx, round.message, round.origin, approve, func(parts ...session.DisplayContentPart) {
				// A usage-only update must survive interruption while a tool is
				// awaiting approval. Do not record duplicate snapshots.
				usage := workerbase.TurnUsageDelta(before, runtime.Usage())
				if len(parts) == 0 && usage == round.usage {
					return
				}
				round.usage = usage
				if displayErr := h.childDisplay(runCtx, key, status, round, false, parts...); displayErr != nil && runCtx.Err() == nil && !errors.Is(displayErr, sessionlog.ErrNoActiveTurn) && h.logger != nil {
					h.logger.Printf("subagent activity display failed session=%s agent=%s error=%v", key.session, status.ID, displayErr)
				}
			})
			round.usage = workerbase.TurnUsageDelta(before, runtime.Usage())
		}
		if err == nil && runCtx.Err() == nil {
			var saveErr error
			status.ReportPath, saveErr = saveChildReport(runCtx, child.root, status.Report)
			if saveErr != nil {
				status.ReportError = boundedToolText(saveErr.Error(), 1024)
			}
		}
		if runCtx.Err() != nil {
			err = runCtx.Err()
		}
		cancel()
		g.mu.Lock()
		if ctx.Err() != nil {
			status.Status = "closed"
			status.Report = ""
		} else if err != nil {
			status.Status = "failed"
			status.Error = boundedToolText(err.Error(), 1024)
		} else {
			status.Status = "completed"
		}
		if status.Background {
			model := status.Model
			if native, ok := runtime.(*nativeChild); ok {
				model = native.agent.Describe().Model
			}
			workerbase.RecordTurnUsage(h.store, key.session, status.Agent, fmt.Sprintf("subagent:%s:%d", status.ID, status.Round), status.Status, model, round.usageProfile, round.origin, round.usage)
		}
		if status.Status == "completed" {
			delete(g.active, child)
		}
		child.status = status
		child.idleSince = time.Now()
		if child.delivery != nil && status.Status != "closed" {
			child.delivery.result = &status
			child.delivery.tryNotify(g.ctx)
		}
		if g.ctx.Err() == nil && (child.delivery == nil || !child.delivery.detached) {
			recordCtx, finish := context.WithTimeout(g.ctx, 5*time.Second)
			if recordErr := h.childDisplay(recordCtx, key, status, round, false); recordErr != nil && !errors.Is(recordErr, sessionlog.ErrNoActiveTurn) && h.logger != nil {
				h.logger.Printf("subagent result display failed session=%s agent=%s error=%v", key.session, status.ID, recordErr)
			}
			finish()
		}
		close(child.done)
		g.mu.Unlock()
		if err != nil {
			return
		}
	}
}
