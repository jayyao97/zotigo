package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type childApproval struct {
	owner  childOwner
	ctx    context.Context
	result chan []session.DisplayApprovalDecision
}

func approveChildDirectory(ctx context.Context, status childStatus, approve workerbase.ChildApprover) error {
	args, _ := json.Marshal(map[string]string{"workdir": status.WorkDir, "mode": status.Mode})
	decisions, err := approve(ctx, []session.DisplayPendingApproval{{ToolCallID: status.ID, ToolName: "spawn_subagent", Arguments: string(args), Reason: "Subagent working directory expands the parent's safe scope"}})
	if err != nil {
		return err
	}
	if len(decisions) != 1 || !decisions[0].Approved {
		return errors.New("subagent working directory denied")
	}
	return nil
}

func (h *handler) childApprover(key childOwner, g *childGroup, child *childAgent, round childRound) workerbase.ChildApprover {
	return func(ctx context.Context, pending []session.DisplayPendingApproval) ([]session.DisplayApprovalDecision, error) {
		// Serialize siblings without holding the group lock while the user decides.
		select {
		case g.approvalGate <- struct{}{}:
			defer func() { <-g.approvalGate }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		g.mu.Lock()
		if ctx.Err() != nil {
			g.mu.Unlock()
			return nil, ctx.Err()
		}
		if child.delivery != nil && child.delivery.detached {
			g.mu.Unlock()
			return nil, errors.New("background action requires approval in an active parent turn")
		}
		child.status.Status = "waiting_approval"
		status := child.status
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			if child.status.Status == "waiting_approval" {
				child.status.Status = "running"
			}
			g.mu.Unlock()
		}()
		for i := range pending {
			pending[i].Source = "subagent:" + status.Name
			if pending[i].Description == "" {
				pending[i].Description = status.WorkDir
			}
		}
		req, err := sessionlog.NewApprovalRequest(key.session, key.turn, pending)
		if err != nil {
			return nil, err
		}
		req.ID = sessionlog.NewID("apr_child")
		waiter := &childApproval{owner: key, ctx: ctx, result: make(chan []session.DisplayApprovalDecision, 1)}
		h.subagents.approvals.Store(req.ID, waiter)
		defer h.subagents.approvals.Delete(req.ID)
		if err = h.childDisplay(ctx, key, status, round, false); err != nil {
			return nil, err
		}
		item := session.DisplayItem{Type: session.DisplayItemApprovalRequest, Turn: &session.DisplayTurn{ID: key.turn}, Approval: &session.DisplayApproval{ID: req.ID, TurnID: key.turn, Pending: req.Pending}}
		if _, err = h.items.AppendItemIf(ctx, key.session, item, func(items []session.DisplayItem) error {
			if sessionlog.LastOpenTurnID(items) != key.turn || !h.workers.Matches(key.session, key.generation) || h.workers.InputStopping(key.session) {
				return sessionlog.ErrNoActiveTurn
			}
			return ctx.Err()
		}); err != nil {
			return nil, err
		}
		h.reconcileHumanRequestState(key.session)
		select {
		case decisions := <-waiter.result:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if decisions == nil {
				return nil, context.Canceled
			}
			status.Status = "running"
			if err = h.childDisplay(ctx, key, status, round, false); err != nil {
				return nil, err
			}
			return decisions, nil
		case <-ctx.Done():
			// Closing a child or timing out must retire its card even if the parent
			// keeps working. Never deliver a late approval to a later round.
			unlock := h.approvalOps.lock(key.session)
			defer unlock()
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			denied := make([]session.DisplayApprovalDecision, len(pending))
			for i, p := range pending {
				denied[i] = session.DisplayApprovalDecision{ToolCallID: p.ToolCallID, Reason: ctx.Err().Error()}
			}
			_, err = h.recordChildDecision(cleanup, req, denied, false)
			if err != nil && !errors.Is(err, sessionlog.ErrNoActiveTurn) && h.logger != nil {
				h.logger.Printf("expire subagent approval %s: %v", req.ID, err)
			}
			return nil, ctx.Err()
		}
	}
}

// The normal worker owns parent approvals. Only an exact, live child receipt
// can route a decision back to a daemon-owned runtime.
func (h *handler) submitChildDecision(ctx context.Context, req sessionlog.ApprovalRequest, decisions []session.DisplayApprovalDecision, stop bool) (wire.ApprovalRequest, error) {
	var zero wire.ApprovalRequest
	value, ok := h.subagents.approvals.Load(req.ID)
	if !ok {
		return zero, errors.New("subagent approval expired")
	}
	waiter := value.(*childApproval)
	key := waiter.owner
	if key.session != req.SessionID || key.turn != req.TurnID || waiter.ctx.Err() != nil || !h.workers.Matches(key.session, key.generation) {
		return zero, errors.New("subagent approval no longer active")
	}
	for _, d := range decisions {
		if d.ModifiedArgs != "" {
			return zero, errors.New("subagent approval cannot change tool arguments")
		}
	}
	if stop {
		// Keep the card pending on failure so the user can retry. The approval
		// lock holds off cancellation cleanup until we record the decision.
		if err := h.stopChildParent(ctx, req); err != nil {
			return zero, fmt.Errorf("stop parent turn: %w", err)
		}
		defer func() { waiter.result <- nil }()
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return h.recordChildDecision(cleanup, req, decisions, false)
	}
	result, err := h.recordChildDecision(ctx, req, decisions, true)
	if err == nil {
		waiter.result <- decisions
	}
	return result, err
}

func (h *handler) stopChildParent(ctx context.Context, req sessionlog.ApprovalRequest) error {
	live, ok := h.registry.Get(req.SessionID)
	if !ok {
		return sessionlog.ErrNoActiveTurn
	}
	_, err := h.pauseExceptApproval(ctx, req.SessionID, live, req.TurnID, req.ID, "")
	if !errors.Is(err, errApprovalPending) {
		return err
	}
	// A parent tool may independently be waiting for approval. Only the
	// worker can atomically deny that tool and stop the parent turn.
	items, _, err := h.items.LoadItems(ctx, req.SessionID)
	if err != nil {
		return err
	}
	if sessionlog.LastOpenTurnID(items) != req.TurnID {
		return sessionlog.ErrNoActiveTurn
	}
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if item.Type == session.DisplayItemTurnStarted {
			break
		}
		if item.Type != session.DisplayItemApprovalRequest || item.Approval == nil || item.Approval.TurnID != req.TurnID || strings.HasPrefix(item.Approval.ID, "apr_child_") {
			continue
		}
		parent, ok := sessionlog.ApprovalFromItems(req.SessionID, item.Approval.ID, items)
		if !ok || parent.Status != sessionlog.ApprovalStatusPending {
			continue
		}
		denied := make([]session.DisplayApprovalDecision, len(parent.Pending))
		for i, p := range parent.Pending {
			denied[i] = session.DisplayApprovalDecision{ToolCallID: p.ToolCallID, Reason: "User stopped the turn during subagent approval"}
		}
		_, err = h.workers.SubmitApproval(ctx, req.SessionID, parent.ID, denied, true)
		return err
	}
	return errApprovalPending
}

func (h *handler) recordChildDecision(ctx context.Context, req sessionlog.ApprovalRequest, decisions []session.DisplayApprovalDecision, requireOpen bool) (wire.ApprovalRequest, error) {
	item := session.DisplayItem{Type: session.DisplayItemApprovalDecision, Turn: &session.DisplayTurn{ID: req.TurnID}, Approval: &session.DisplayApproval{ID: req.ID, TurnID: req.TurnID, Decisions: decisions}}
	saved, err := h.items.AppendItemIf(ctx, req.SessionID, item, func(items []session.DisplayItem) error {
		current, ok := sessionlog.ApprovalFromItems(req.SessionID, req.ID, items)
		if !ok || current.Status != sessionlog.ApprovalStatusPending || (requireOpen && sessionlog.LastOpenTurnID(items) != req.TurnID) {
			return sessionlog.ErrNoActiveTurn
		}
		return nil
	})
	if err != nil {
		return wire.ApprovalRequest{}, err
	}
	h.reconcileHumanRequestState(req.SessionID)
	return sessionlog.PublicApprovalRequest(sessionlog.ResolvedApprovalFromDecision(req, decisions, saved.CreatedAt)), nil
}
