package codexworker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

// A tracked command survives maxBackgroundListMisses consecutive failed list
// queries. A command once confirmed running must also have gone unconfirmed
// for runningBackgroundGrace, so a few quick turns cannot spend the budget.
// Both keep a transient RPC failure from dropping a live listener without
// letting an unreachable app-server pin the worker forever.
const (
	maxBackgroundListMisses = 3
	runningBackgroundGrace  = 30 * time.Second
)

type backgroundState int

const (
	// backgroundUnverified: the turn ended without a result and liveness could
	// not be queried yet.
	backgroundUnverified backgroundState = iota
	// backgroundRunning: confirmed by a successful list query.
	backgroundRunning
	// backgroundGone: no longer listed, but its late item/completed may still
	// arrive. It no longer keeps the worker alive.
	backgroundGone
)

// backgroundCommand is a commandExecution that outlived its turn. Codex keeps
// such terminals running while this worker holds the thread and app-server;
// the daemon defers idle reclaim while any command is unverified or running.
type backgroundCommand struct {
	state     backgroundState
	processID string
	misses    int
	lastSeen  time.Time // last successful query that listed it
	tool      codexBackgroundToolContext
}

type codexBackgroundToolContext struct {
	TurnID     string
	ToolName   string
	NativeName string
	Arguments  string
}

type codexBackgroundTerminal struct {
	ItemID    string `json:"itemId"`
	ProcessID string `json:"processId"`
}

// listBackgroundTerminals returns one complete snapshot of the thread's
// background terminals. An incomplete pagination is an error, never a partial
// snapshot, so a missed page cannot look like an exited command.
func (r *Runtime) listBackgroundTerminals(ctx context.Context) ([]codexBackgroundTerminal, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var all []codexBackgroundTerminal
	seen := make(map[string]bool)
	cursor := ""
	const maxPages = 64
	for range maxPages {
		params := map[string]any{"threadId": r.threadID}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var resp struct {
			Data       []codexBackgroundTerminal `json:"data"`
			NextCursor *string                   `json:"nextCursor"`
		}
		if err := r.app.Call(callCtx, "thread/backgroundTerminals/list", params, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Data...)
		if resp.NextCursor == nil || strings.TrimSpace(*resp.NextCursor) == "" {
			return all, nil
		}
		cursor = strings.TrimSpace(*resp.NextCursor)
		if seen[cursor] {
			return nil, fmt.Errorf("background terminals list repeated cursor %q", cursor)
		}
		seen[cursor] = true
	}
	return nil, fmt.Errorf("background terminals list exceeded %d pages", maxPages)
}

func (r *Runtime) trackBackground(itemID string, command *backgroundCommand) {
	if r.background == nil {
		r.background = make(map[string]*backgroundCommand)
	}
	r.background[itemID] = command
}

func (r *Runtime) hasLiveBackground() bool {
	for _, command := range r.background {
		if command.state != backgroundGone {
			return true
		}
	}
	return false
}

// syncBackground re-queries Codex and reconciles tracked commands.
func (r *Runtime) syncBackground(ctx context.Context) error {
	if r.app == nil || r.threadID == "" {
		return nil
	}
	list, err := r.listBackgroundTerminals(ctx)
	return r.reconcileBackground(ctx, list, err)
}

// reconcileBackground is the only place that changes background liveness.
// A successful snapshot is authoritative; a failed query only counts a miss.
func (r *Runtime) reconcileBackground(ctx context.Context, list []codexBackgroundTerminal, listErr error) error {
	if listErr == nil {
		live := make(map[string]codexBackgroundTerminal, len(list))
		for _, terminal := range list {
			if terminal.ItemID != "" {
				live[terminal.ItemID] = terminal
			}
		}
		for itemID, command := range r.background {
			terminal, alive := live[itemID]
			switch {
			case alive && command.state != backgroundRunning:
				// First confirmation, or a gone command listed again.
				if err := r.appendBackgroundRunning(itemID, command.tool.ToolName, terminal.ProcessID); err != nil {
					return err
				}
				fallthrough
			case alive:
				command.state, command.processID, command.misses, command.lastSeen = backgroundRunning, terminal.ProcessID, 0, time.Now()
			case command.state == backgroundUnverified:
				// Never seen alive and now absent: the provisional
				// "exit status not received" result is final.
				r.dispatchPostToolUseWithContext(ctx, itemID, exitStatusUnknownResult(itemID, command.tool.ToolName), "unknown", command.tool)
				delete(r.background, itemID)
			case command.state == backgroundRunning:
				if err := r.markBackgroundGone(command, itemID); err != nil {
					return err
				}
			}
		}
		for itemID, terminal := range live {
			if _, tracked := r.background[itemID]; !tracked {
				r.trackBackground(itemID, &backgroundCommand{state: backgroundRunning, processID: terminal.ProcessID, lastSeen: time.Now()})
			}
		}
	} else {
		for itemID, command := range r.background {
			if command.state == backgroundGone {
				continue
			}
			command.misses++
			if command.misses < maxBackgroundListMisses {
				continue
			}
			if command.state == backgroundUnverified {
				r.dispatchPostToolUseWithContext(ctx, itemID, exitStatusUnknownResult(itemID, command.tool.ToolName), "unknown", command.tool)
				delete(r.background, itemID)
			} else if time.Since(command.lastSeen) >= runningBackgroundGrace {
				if err := r.markBackgroundGone(command, itemID); err != nil {
					return err
				}
			}
		}
	}
	r.reportBackground(ctx)
	return nil
}

// markBackgroundGone stops keeping a running command alive. Its display
// becomes "exit status not received" until a late item/completed, which still
// uses the original call context, replaces it.
func (r *Runtime) markBackgroundGone(command *backgroundCommand, itemID string) error {
	command.state = backgroundGone
	return r.Append(zotigosession.DisplayItem{
		Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
		Content: []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: exitStatusUnknownResult(itemID, command.tool.ToolName)}},
	})
}

// reportBackground sends the daemon the commands that keep this worker alive
// when that set changes. A failed send stays pending and is retried by the
// background poll, so the daemon never misses the final empty set.
func (r *Runtime) reportBackground(ctx context.Context) {
	terminals := make([]wire.BackgroundTerminal, 0, len(r.background))
	for itemID, command := range r.background {
		if command.state == backgroundGone {
			continue
		}
		terminals = append(terminals, wire.BackgroundTerminal{
			ItemID:    itemID,
			ProcessID: command.processID,
			Verified:  command.state == backgroundRunning,
		})
	}
	slices.SortFunc(terminals, func(a, b wire.BackgroundTerminal) int { return strings.Compare(a.ItemID, b.ItemID) })
	if !r.backgroundReportPending && slices.Equal(terminals, r.backgroundReported) {
		r.flushDeferredIdle(ctx)
		return
	}
	if r.writer != nil {
		if err := r.writer.SendBackgroundTerminals(ctx, wire.BackgroundTerminals{Terminals: terminals}); err != nil {
			r.backgroundReportPending = true
			return
		}
	}
	r.backgroundReported = terminals
	r.backgroundReportPending = false
	r.flushDeferredIdle(ctx)
}

// sendIdle reports the session idle. While live commands have not reached
// the daemon, Idle waits for that report: otherwise the daemon could reclaim
// the worker, and the commands with it, before learning about them.
func (r *Runtime) sendIdle(ctx context.Context, commandSequence uint64) error {
	if r.writer == nil || r.messagePending {
		return nil
	}
	if r.backgroundReportPending && r.hasLiveBackground() {
		r.idleDeferred = true
		return nil
	}
	r.idleDeferred = false
	return r.writer.SendIdle(ctx, wire.Idle{CommandSequence: commandSequence})
}

// flushDeferredIdle sends the held Idle with the latest command sequence:
// commands applied meanwhile without a turn (such as an approval policy
// change) would make an Idle with the old sequence stale. A turn started
// meanwhile sends its own Idle when it ends.
func (r *Runtime) flushDeferredIdle(ctx context.Context) {
	if !r.idleDeferred || r.writer == nil {
		return
	}
	if r.activeTurnID != "" || r.messagePending {
		r.idleDeferred = false
		return
	}
	if r.writer.SendIdle(ctx, wire.Idle{CommandSequence: r.commandSequence}) == nil {
		r.idleDeferred = false
	}
}

// needsBackgroundSync reports whether the poll should run: some command keeps
// the worker alive, or a report or the Idle waiting on it was not delivered.
func (r *Runtime) needsBackgroundSync() bool {
	return r.backgroundReportPending || r.idleDeferred || r.hasLiveBackground()
}

func (r *Runtime) appendBackgroundRunning(itemID, toolName, processID string) error {
	return r.Append(zotigosession.DisplayItem{
		Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
		Content: []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: &zotigosession.DisplayToolResult{
			ToolCallID: itemID,
			ToolName:   toolName,
			ResultType: "text",
			Text:       "Running in background",
			JSON:       map[string]any{"status": "background_running", "process_id": processID},
		}}},
	})
}

func exitStatusUnknownResult(itemID, toolName string) *zotigosession.DisplayToolResult {
	return &zotigosession.DisplayToolResult{
		ToolCallID: itemID,
		ToolName:   toolName,
		ResultType: "text",
		Text:       "Exit status not received",
		JSON:       map[string]any{"status": "exit_status_unknown"},
	}
}
