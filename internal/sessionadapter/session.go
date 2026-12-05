package sessionadapter

import (
	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
)

// Trigger notifications and scheduled runs are host input, so they never become the session's
// prompt preview, which clients also use as the fallback title. History may
// still hold notifications recorded under the pre-rename source.
func isHostSource(source string) bool {
	return source == protocol.RequestSourceTrigger || source == protocol.RequestSourceSchedule || source == "completion_trigger"
}

func LastUserPrompt(history []protocol.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		message := history[i]
		if message.Role != protocol.RoleUser || message.IsContextualUser() {
			continue
		}
		if message.Metadata != nil && message.Metadata.RequestContext != nil && isHostSource(message.Metadata.RequestContext.Source) {
			continue
		}
		return message.DisplayString()
	}
	return ""
}

func ApplySnapshot(sess *session.Session, snap agent.Snapshot, lastPrompt string) {
	sess.AgentSnapshot = snap
	sess.Turns = ConvertAgentTurns(snap.Turns)
	if lastPrompt != "" {
		sess.LastPrompt = lastPrompt
	}
}

func ConvertAgentTurns(turns []agent.TurnAudit) []session.Turn {
	result := make([]session.Turn, len(turns))
	for i, turn := range turns {
		result[i] = session.Turn{
			ID:                turn.ID,
			CreatedAt:         turn.CreatedAt,
			UpdatedAt:         turn.UpdatedAt,
			UserPromptSummary: turn.UserPromptSummary,
			SnapshotStatus:    session.SnapshotStatus(turn.SnapshotStatus),
			SnapshotID:        turn.SnapshotID,
		}
		if len(turn.SafetyEvents) > 0 {
			result[i].SafetyEvents = make([]session.SafetyEvent, len(turn.SafetyEvents))
			for j, event := range turn.SafetyEvents {
				result[i].SafetyEvents[j] = session.SafetyEvent{
					Timestamp:          event.Timestamp,
					TurnID:             event.TurnID,
					ToolCallID:         event.ToolCallID,
					ToolName:           event.ToolName,
					ToolArgsSummary:    event.ToolArgsSummary,
					DecisionSource:     session.SafetyDecisionSource(event.DecisionSource),
					Decision:           session.SafetyDecision(event.Decision),
					Reason:             event.Reason,
					RiskLevel:          event.RiskLevel,
					SnapshotStatus:     session.SnapshotStatus(event.SnapshotStatus),
					SnapshotID:         event.SnapshotID,
					ClassifierProvider: event.ClassifierProvider,
					ClassifierModel:    event.ClassifierModel,
					ContextSummary: session.ContextSummary{
						UserPrompt:     event.ContextSummary.UserPrompt,
						RecentActions:  append([]string(nil), event.ContextSummary.RecentActions...),
						Trigger:        event.ContextSummary.Trigger,
						RequestContext: event.ContextSummary.RequestContext.Clone(),
					},
					RawContext: event.RawContext,
				}
			}
		}
	}
	return result
}
