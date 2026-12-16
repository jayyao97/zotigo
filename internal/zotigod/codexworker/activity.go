package codexworker

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

// Thread items are an open union. Keep dialogue, internal events and native
// tools on their existing paths. New item types get display-only cards.
func displayActivity(kind string) bool {
	switch kind {
	case "", "userMessage", "agentMessage", "hookPrompt", "functionCallOutput", "plan", "reasoning",
		"contextCompaction", "enteredReviewMode", "exitedReviewMode", "imageGeneration":
		return false
	case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "collabAgentToolCall", "subAgentActivity":
		return false
	}
	return true
}

// Unknown variants may reuse fields such as command or error with unrelated
// types. Never decode those into the execution or approval structures.
func (item *ThreadItem) UnmarshalJSON(data []byte) error {
	var header struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return err
	}
	if !displayActivity(header.Type) {
		type nativeItem ThreadItem
		*item = ThreadItem{}
		return json.Unmarshal(data, (*nativeItem)(item))
	}
	*item = ThreadItem{ID: header.ID, Type: header.Type}
	var fields struct {
		Action    json.RawMessage `json:"action"`
		Query     string          `json:"query"`
		Path      string          `json:"path"`
		Status    string          `json:"status"`
		Success   json.RawMessage `json:"success"`
		Started   int64           `json:"startedAtMs"`
		Completed int64           `json:"completedAtMs"`
		Duration  *int64          `json:"durationMs"`
	}
	// Optional fields with incompatible shapes are unavailable for display.
	_ = json.Unmarshal(data, &fields)
	item.Status = fields.Status
	switch string(fields.Success) {
	case "true":
		item.Status = "completed"
	case "false":
		item.Status = "failed"
	}
	if fields.Duration != nil && *fields.Duration >= 0 {
		item.DurationMS = fields.Duration
	} else if fields.Started > 0 && fields.Completed >= fields.Started {
		duration := fields.Completed - fields.Started
		item.DurationMS = &duration
	}
	var action struct {
		Type    string   `json:"type"`
		URL     string   `json:"url"`
		Query   string   `json:"query"`
		Queries []string `json:"queries"`
		Pattern string   `json:"pattern"`
	}
	_ = json.Unmarshal(fields.Action, &action)
	args := make(map[string]string)
	if activityLabel.MatchString(action.Type) {
		args["action"] = action.Type
	}
	switch item.Type {
	case "webSearch":
		if action.Type == "findInPage" && action.Pattern != "" && !strings.Contains(action.Pattern, "://") {
			args["pattern"] = activityText(strings.Join(strings.Fields(action.Pattern), " "))
		}
		raw := action.URL
		if raw == "" {
			raw = fields.Query
		}
		if parsed, err := url.Parse(raw); err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Hostname() != "" {
			parsed.User = nil
			parsed.RawQuery = ""
			parsed.ForceQuery = false
			parsed.Fragment = ""
			args["url"] = activityText(parsed.String())
		} else if action.Type == "search" || action.Type == "" {
			query := action.Query
			if query == "" && len(action.Queries) > 0 {
				query = strings.Join(action.Queries[:min(5, len(action.Queries))], " · ")
			}
			if query == "" {
				query = fields.Query
			}
			if query != "" && !strings.Contains(query, "://") {
				args["query"] = activityText(strings.Join(strings.Fields(query), " "))
			}
		}
	case "imageView":
		if fields.Path != "" {
			args["file"] = activityText(path.Base(strings.ReplaceAll(fields.Path, `\`, "/")))
		}
	}
	item.activityArgs = args
	return nil
}

var activityLabel = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,79}$`)

func activityText(text string) string {
	text = sessionlog.RedactSecrets(text)
	if len(text) > 512 {
		text = strings.ToValidUTF8(text[:512], "") + "…"
	}
	return text
}

func (item ThreadItem) activityName() string {
	// A future item named like a privileged tool must not inherit its UI.
	if activityLabel.MatchString(item.Type) {
		return "codex." + item.Type
	}
	return "codex.activity"
}

func (item ThreadItem) activityResult() *session.DisplayToolResult {
	status := "completed"
	switch strings.ToLower(item.Status) {
	case "", "completed", "succeeded", "success":
	case "failed", "declined", "denied", "interrupted", "cancelled", "canceled", "error":
		status = strings.ToLower(item.Status)
	default:
		status = "exit_status_unknown"
	}
	details := map[string]any{"status": status}
	if item.DurationMS != nil {
		details["duration_ms"] = *item.DurationMS
	}
	// Some events carry the URL or action only on completion.
	for key, value := range item.activityArgs {
		details[key] = value
	}
	return &session.DisplayToolResult{
		ToolCallID: item.ID, ToolName: item.activityName(), ResultType: "json",
		JSON: details, IsError: status != "completed" && status != "exit_status_unknown",
		Metadata: map[string]any{"codex_activity": true},
	}
}

// An app-server can emit just item/completed. Synthesize the missing call
// and never register these cards as executable tools or invoke their hooks.
// Each entry holds a provisional result until the final one is emitted.
// A nil value marks an already delivered result.
type activityTracker map[string]*session.DisplayToolResult

func (tracker activityTracker) observe(item ThreadItem, completed bool) []session.DisplayContentPart {
	if item.ID == "" {
		return nil
	}
	var parts []session.DisplayContentPart
	pending, seen := tracker[item.ID]
	if seen && pending == nil {
		return nil
	}
	if !seen {
		call := item.activityCall()
		if !completed {
			item.Status = "unknown"
			tracker[item.ID] = item.activityResult()
		}
		parts = append(parts, session.DisplayContentPart{Type: "tool_call", ToolCall: call})
	}
	if completed {
		result := item.activityResult()
		if pending != nil {
			details := result.JSON.(map[string]any)
			for key, value := range pending.JSON.(map[string]any) {
				if _, ok := details[key]; !ok {
					details[key] = value
				}
			}
		}
		if provisionalToolResult(result) {
			tracker[item.ID] = result
		} else {
			tracker[item.ID] = nil
			parts = append(parts, session.DisplayContentPart{Type: "tool_result", ToolResult: result})
		}
	}
	return parts
}

func (item ThreadItem) activityCall() *session.DisplayToolCall {
	args := "{}"
	if len(item.activityArgs) > 0 {
		data, _ := json.Marshal(item.activityArgs)
		args = string(data)
	}
	return &session.DisplayToolCall{ID: item.ID, Name: item.activityName(), Arguments: args, CodexActivity: true}
}

func (r *Runtime) recordActivity(ctx context.Context, item ThreadItem, completed bool) error {
	if r.activities == nil {
		r.activities = make(activityTracker)
	}
	for _, part := range r.activities.observe(item, completed) {
		if part.ToolCall != nil {
			r.trackDisplayItem(item.ID, "tool_progress")
		}
		if err := r.appendActivityPart(ctx, item.ID, part); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) appendActivityPart(ctx context.Context, id string, part session.DisplayContentPart) error {
	display := session.DisplayItem{
		Type: session.DisplayItemAssistantMessage, Role: "assistant",
		Turn: &session.DisplayTurn{ID: r.activeTurnID}, BeforeInputID: r.displayItems[id].beforeInputID,
		Content: []session.DisplayContentPart{part},
	}
	if part.ToolCall != nil {
		display.ID = id
	}
	_, err := r.appendUniqueToolItem(ctx, display)
	return err
}

// A snapshot in an interrupted turn does not establish whether a
// statusless activity completed. An explicit item/completed event does.
func snapshotActivity(item ThreadItem, turnStatus string) ThreadItem {
	if item.Status == "" && !strings.EqualFold(turnStatus, "completed") {
		item.Status = "unknown"
	}
	return item
}

// Ephemeral children have no history refresh. Reconcile the terminal
// snapshot before closing calls that still lack an authoritative result.
func (tracker activityTracker) snapshot(turn Turn) []session.DisplayContentPart {
	var parts []session.DisplayContentPart
	for _, item := range turn.Items {
		if displayActivity(item.Type) {
			parts = append(parts, tracker.observe(snapshotActivity(item, turn.Status), true)...)
		}
	}
	return parts
}

func (tracker activityTracker) pending() []session.DisplayContentPart {
	var parts []session.DisplayContentPart
	for _, result := range tracker {
		if result != nil {
			parts = append(parts, session.DisplayContentPart{Type: "tool_result", ToolResult: result})
		}
	}
	return parts
}

func (r *Runtime) finishActivities(ctx context.Context) error {
	for _, part := range r.activities.pending() {
		if err := r.appendActivityPart(ctx, part.ToolResult.ToolCallID, part); err != nil {
			return err
		}
	}
	r.activities = nil
	return nil
}
