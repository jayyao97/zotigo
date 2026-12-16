package zotigod

import (
	"context"
	"time"
)

// Authenticate every operation, including list, wait and close. A local user,
// a delegated task and different Channel senders can share a Session.
func childScope(caller sessionToolCaller) string {
	parts := []string{caller.WorkspaceID, caller.Stored.WorkingDirectory, triggerPolicy(caller.Stored), caller.DelegationID}
	if origin := caller.Origin; origin != nil {
		parts = append(parts, origin.Source, origin.ConnectionID, origin.ConversationID, origin.ExternalConversation, origin.Actor.ID, origin.Actor.Role)
	}
	return toolDigest(parts...)
}

func (m *childManager) group(id string, create bool) *childGroup {
	m.mu.Lock()
	defer m.mu.Unlock()
	if group := m.groups[id]; (group != nil && group.ctx.Err() == nil) || !create {
		return group
	}
	if m.groups == nil {
		m.groups = make(map[string]*childGroup)
	}
	service := m.service
	if service == nil {
		service = context.Background()
	}
	ctx, cancel := context.WithCancel(service)
	group := &childGroup{ctx: ctx, cancel: cancel, approvalGate: make(chan struct{}, 1), children: make(map[string]*childAgent), receipts: make(map[string]childReceipt)}
	m.groups[id] = group
	go m.reap(id, group)
	return group
}

func (m *childManager) reap(id string, g *childGroup) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	defer func() {
		m.mu.Lock()
		if m.groups[id] == g {
			delete(m.groups, id)
		}
		m.mu.Unlock()
	}()
	for {
		select {
		case <-g.ctx.Done():
			return
		case now := <-ticker.C:
			if g.expire(now) {
				return
			}
		}
	}
}

func (g *childGroup) expire(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, child := range g.children {
		// A completed background round cannot notify until its parent ends.
		if delivery := child.delivery; delivery != nil && !delivery.detached && delivery.notify != nil {
			continue
		}
		if !child.idleSince.IsZero() && now.Sub(child.idleSince) >= time.Hour {
			// Revoke any delivery waiting on the queue lock before another
			// launch can reserve this slot. The final insert also holds g.mu.
			if child.delivery != nil {
				child.delivery.notify = nil
			}
			child.cancel()
			delete(g.children, id)
		}
	}
	if len(g.children) > 0 || len(g.active) > 0 {
		return false
	}
	g.cancel()
	return true
}

// An idle parent may have left the worker registry entirely. Keep the
// daemon alive until each child exits and its pending report is durable.
func (m *childManager) blocksUpdate() bool {
	m.mu.Lock()
	groups := make([]*childGroup, 0, len(m.groups))
	for _, g := range m.groups {
		groups = append(groups, g)
	}
	m.mu.Unlock()
	for _, g := range groups {
		if g.blocksUpdate() {
			return true
		}
	}
	return false
}

func (g *childGroup) blocksUpdate() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.active) > 0 {
		return true
	}
	for _, child := range g.children {
		if child.delivery != nil && child.delivery.notify != nil {
			return true
		}
	}
	return false
}

func (m *childManager) busy(id string) bool {
	g := m.group(id, false)
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.active) != 0
}

func (m *childManager) stop(id, generation, turn string) {
	m.retire(id, generation, turn, false)
}

// A terminal event only owns work dispatched by its worker and turn.
// Reusing a child moves approval routing and display events to the new turn.
func (m *childManager) retire(id, generation, turn string, completed bool) {
	if generation == "" && turn == "" {
		m.mu.Lock()
		if group := m.groups[id]; group != nil {
			group.cancel()
			delete(m.groups, id)
		}
		m.mu.Unlock()
		return
	}
	g := m.group(id, false)
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for key := range g.waits {
		if (generation == "" || key.generation == generation) && (turn == "" || key.turn == turn) {
			g.releaseWait(key, false)
		}
	}
	for childID, child := range g.children {
		if (generation != "" && child.owner.generation != generation) || (turn != "" && child.owner.turn != turn) {
			continue
		}
		if delivery := child.delivery; delivery != nil {
			if delivery.detached {
				continue
			}
			// An outstanding approval belongs to the original turn only.
			if completed && child.status.Status != "waiting_approval" {
				delivery.detached = true
				if delivery.result != nil && delivery.notify != nil {
					// Start the full delivery window when both parties are ready.
					child.idleSince = time.Now()
				}
				delivery.tryNotify(g.ctx)
				continue
			}
			delivery.notify = nil
			child.delivery = nil
		}
		if child.status.Status != "completed" {
			child.cancel()
			delete(g.children, childID)
		}
	}
}
