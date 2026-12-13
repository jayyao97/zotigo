// Package subagent provides shared helpers for daemon-managed child agents.
package subagent

import (
	"path/filepath"
	"strings"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/transport"
)

func ReportDirectory(root string) string { return filepath.Join(root, "artifacts", "subagent-reports") }

// DeniedToolResults fails closed for any action without a matching approval.
func DeniedToolResults(results []transport.ApprovalResult, pending []*agent.PendingAction) map[string]protocol.ToolResult {
	byID := make(map[string]transport.ApprovalResult, len(results))
	for _, result := range results {
		byID[result.ToolCallID] = result
	}
	denied := make(map[string]protocol.ToolResult)
	for _, action := range pending {
		result, decided := byID[action.ToolCallID]
		if decided && result.Approved {
			continue
		}
		reason := result.Reason
		if reason == "" {
			if decided {
				reason = "User denied permission"
			} else {
				reason = "No approval decision received"
			}
		}
		denied[action.ToolCallID] = protocol.ToolResult{
			ToolCallID: action.ToolCallID,
			ToolName:   action.Name,
			Type:       protocol.ToolResultTypeExecutionDenied,
			Reason:     reason,
			IsError:    true,
		}
	}
	return denied
}

func ChildInstructions(readOnly bool) string {
	base := `You are a Zotigo subagent. Complete the assigned task fully and return only a concise report for the parent agent to use.

You start with no parent conversation history. Trust only the task briefing and what you inspect with tools.
Do not ask the user questions. Do not spawn other agents. Stay inside the requested scope.
Report concrete findings, relevant file paths, and any errors or uncertainty.`

	if readOnly {
		base += `

You are in read-only exploration mode. Do not create, edit, delete, move, copy, install, commit, or run shell commands. Use read_file, grep, glob, web_search, and web_fetch when available.`
	}

	return base
}

// LatestReport never reuses a previous round’s report for an empty reply.
func LatestReport(history []protocol.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == protocol.RoleUser {
			break
		}
		if history[i].Role != protocol.RoleAssistant {
			continue
		}
		var parts []string
		for _, part := range history[i].Content {
			if part.Type == protocol.ContentTypeText && strings.TrimSpace(part.Text) != "" {
				parts = append(parts, part.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return ""
}
