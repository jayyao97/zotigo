package session

import (
	"fmt"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
)

type DisplayItemType string

const (
	DisplayItemUserMessage           DisplayItemType = "user_message"
	DisplayItemSteeringMessage       DisplayItemType = "steering_message"
	DisplayItemSessionCommand        DisplayItemType = "session_command"
	DisplayItemAssistantMessage      DisplayItemType = "assistant_message"
	DisplayItemError                 DisplayItemType = "error"
	DisplayItemTurnStarted           DisplayItemType = "turn_started"
	DisplayItemTurnPaused            DisplayItemType = "turn_paused"
	DisplayItemTurnCompleted         DisplayItemType = "turn_completed"
	DisplayItemTurnFailed            DisplayItemType = "turn_failed"
	DisplayItemTurnInterrupted       DisplayItemType = "turn_interrupted"
	DisplayItemApprovalRequest       DisplayItemType = "approval_request"
	DisplayItemApprovalDecision      DisplayItemType = "approval_decision"
	DisplayItemInteractionRequest    DisplayItemType = "interaction_request"
	DisplayItemInteractionResponse   DisplayItemType = "interaction_response"
	DisplayItemContextCompacted      DisplayItemType = "context_compacted"
	DisplayItemProfileChanged        DisplayItemType = "profile_changed"
	DisplayItemProfileFailed         DisplayItemType = "profile_change_failed"
	DisplayItemApprovalPolicyChanged DisplayItemType = "approval_policy_changed"
	DisplayItemToolExecutionStarted  DisplayItemType = "tool_execution_started"
	DisplayItemContextUsageUpdated   DisplayItemType = "context_usage_updated"
	DisplayItemRequestRetry          DisplayItemType = "request_retry"
	DisplayItemModelUsageUpdated     DisplayItemType = "model_usage_updated"
)

type DisplayContentPart struct {
	Type       string             `json:"type"`
	Text       string             `json:"text,omitempty"`
	Image      *DisplayMediaPart  `json:"image,omitempty"`
	ToolCall   *DisplayToolCall   `json:"tool_call,omitempty"`
	ToolResult *DisplayToolResult `json:"tool_result,omitempty"`
}

type DisplaySubagent struct {
	Model       string          `json:"model,omitempty"`
	ProfileName string          `json:"profile_name,omitempty"`
	SubagentID  string          `json:"subagent_id,omitempty"`
	Round       int             `json:"round,omitempty"`
	Usage       *protocol.Usage `json:"usage,omitempty"`
	ToolCallID  string          `json:"tool_call_id"`
	Name        string          `json:"name,omitempty"`
	AgentType   string          `json:"agent_type,omitempty"`
	WorkDir     string          `json:"workdir,omitempty"`
	Description string          `json:"description,omitempty"`
	Status      string          `json:"status,omitempty"`
}

type DisplayToolCall struct {
	CodexActivity bool   `json:"codex_activity,omitempty"`
	ID            string `json:"id,omitempty"`
	Name          string `json:"name,omitempty"`
	Arguments     string `json:"arguments,omitempty"`
}

type DisplayToolResult struct {
	ToolCallID string                         `json:"tool_call_id,omitempty"`
	ToolName   string                         `json:"tool_name,omitempty"`
	ResultType string                         `json:"result_type,omitempty"`
	Text       string                         `json:"text,omitempty"`
	JSON       any                            `json:"json,omitempty"`
	Reason     string                         `json:"reason,omitempty"`
	Content    []DisplayToolResultContentPart `json:"content,omitempty"`
	IsError    bool                           `json:"is_error,omitempty"`
	Metadata   map[string]any                 `json:"metadata,omitempty"`
}

type DisplayToolExecution struct {
	TurnID     string `json:"turn_id,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`
}

type DisplayContextUsage struct {
	ProfileKey string    `json:"profile_key,omitempty"`
	Tokens     int       `json:"tokens"`
	Window     int       `json:"window"`
	Status     string    `json:"status,omitempty"`
	Source     string    `json:"source,omitempty"`
	UpdatedAt  time.Time `json:"updated_at,omitempty"`
}

type DisplayToolResultContentPart struct {
	Type  string            `json:"type"`
	Text  string            `json:"text,omitempty"`
	Image *DisplayMediaPart `json:"image,omitempty"`
}

type DisplayMediaPart struct {
	Data      []byte `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
	FileID    string `json:"file_id,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	SizeBytes int    `json:"size_bytes,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
}

type DisplayTurn struct {
	ChildUsage           *protocol.Usage            `json:"child_usage,omitempty"`
	Generations          []protocol.GenerationUsage `json:"generations,omitempty"`
	FirstTextMS          *int64                     `json:"first_text_ms,omitempty"`
	ID                   string                     `json:"id,omitempty"`
	Reason               string                     `json:"reason,omitempty"`
	Status               string                     `json:"status,omitempty"`
	ProviderFinishReason string                     `json:"provider_finish_reason,omitempty"`
	LastAgentMessage     string                     `json:"last_agent_message,omitempty"`
	DurationMS           int64                      `json:"duration_ms,omitempty"`
	Usage                *protocol.Usage            `json:"usage,omitempty"`
	Runtime              *DisplayRuntime            `json:"runtime,omitempty"`
}

type DisplayRuntime struct {
	ContextBytes    int    `json:"context_bytes,omitempty"`
	MeasureCalls    bool   `json:"-"`
	Agent           string `json:"agent,omitempty"`
	ProfileName     string `json:"profile_name,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

type DisplayApproval struct {
	ID        string                    `json:"id,omitempty"`
	TurnID    string                    `json:"turn_id,omitempty"`
	Pending   []DisplayPendingApproval  `json:"pending,omitempty"`
	Decisions []DisplayApprovalDecision `json:"decisions,omitempty"`
}

type DisplayPendingApproval struct {
	ToolCallID       string `json:"tool_call_id,omitempty"`
	ToolName         string `json:"tool_name,omitempty"`
	Arguments        string `json:"arguments,omitempty"`
	Description      string `json:"description,omitempty"`
	Reason           string `json:"reason,omitempty"`
	RiskLevel        string `json:"risk_level,omitempty"`
	Source           string `json:"source,omitempty"`
	RequiresSnapshot bool   `json:"requires_snapshot,omitempty"`
}

type DisplayApprovalDecision struct {
	ToolCallID   string `json:"tool_call_id,omitempty"`
	Approved     bool   `json:"approved"`
	Reason       string `json:"reason,omitempty"`
	ModifiedArgs string `json:"modified_args,omitempty"`
}

type DisplayInteraction struct {
	ReplyAsMessage bool                         `json:"reply_as_message,omitempty"`
	ID             string                       `json:"id,omitempty"`
	Kind           string                       `json:"kind,omitempty"`
	Status         string                       `json:"status,omitempty"`
	TurnID         string                       `json:"turn_id,omitempty"`
	ItemID         string                       `json:"item_id,omitempty"`
	Requester      *DisplayInteractionRequester `json:"requester,omitempty"`
	Questions      []DisplayInteractionQuestion `json:"questions,omitempty"`
	Answers        map[string][]string          `json:"answers,omitempty"`
	IsBlocking     bool                         `json:"is_blocking,omitempty"`
	AutoResolveMS  *uint64                      `json:"auto_resolve_ms,omitempty"`
}

type DisplayInteractionRequester struct {
	Agent    string `json:"agent,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	Name     string `json:"name,omitempty"`
}

type DisplayInteractionQuestion struct {
	ID       string                     `json:"id"`
	Header   string                     `json:"header,omitempty"`
	Question string                     `json:"question"`
	IsOther  bool                       `json:"is_other,omitempty"`
	IsSecret bool                       `json:"is_secret,omitempty"`
	Options  []DisplayInteractionOption `json:"options,omitempty"`
}

type DisplayInteractionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type DisplayCommand struct {
	Type           string                   `json:"type,omitempty"`
	Text           string                   `json:"text,omitempty"`
	Skills         []string                 `json:"skills,omitempty"`
	Images         []DisplayCommandImage    `json:"images,omitempty"`
	TurnID         string                   `json:"turn_id,omitempty"`
	Reason         string                   `json:"reason,omitempty"`
	RequireIdle    bool                     `json:"require_idle,omitempty"`
	Profile        string                   `json:"profile,omitempty"`
	ApprovalPolicy string                   `json:"approval_policy,omitempty"`
	RequestContext *protocol.RequestContext `json:"request_context,omitempty"`
}

// A cross-runtime switch extends the existing timeline separator so older
// clients can render the change without understanding runtime metadata.
type DisplayRuntimeChange struct {
	From DisplayRuntime `json:"from"`
	To   DisplayRuntime `json:"to"`
}

type DisplayProfileChange struct {
	RuntimeChange *DisplayRuntimeChange `json:"runtime_change,omitempty"`
	CommandID     string                `json:"command_id,omitempty"`
	From          string                `json:"from,omitempty"`
	To            string                `json:"to,omitempty"`
}

type DisplayApprovalPolicyChange struct {
	CommandID string `json:"command_id,omitempty"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
}

type DisplayCommandImage struct {
	MimeType  string `json:"mime_type,omitempty"`
	SizeBytes int    `json:"size_bytes,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	BlobPath  string `json:"blob_path,omitempty"`
	Data      []byte `json:"-"`
}

type DisplayContextCompaction struct {
	OriginalTokens   int `json:"original_tokens"`
	CompressedTokens int `json:"compressed_tokens"`
	MessagesBefore   int `json:"messages_before"`
	MessagesAfter    int `json:"messages_after"`
}

// DisplayReport contains navigation hints, never an instruction or an access grant.
type DisplayReport struct {
	Title   string         `json:"title,omitempty"`
	Kind    string         `json:"kind"`
	TaskID  string         `json:"task_id,omitempty"`
	Version int            `json:"version,omitempty"`
	Sources []ReportSource `json:"sources,omitempty"`
}

type ReportSource struct {
	Session string `json:"session"`
	// Through is a terminal boundary. Sequence identifies exact quoted evidence.
	Through  uint64 `json:"through,omitempty"`
	Sequence uint64 `json:"sequence,omitempty"`
}

type DisplayItem struct {
	Report *DisplayReport `json:"report,omitempty"`
	// Legacy Codex imports could date old messages at the instant of import.
	// New writers preserve historical dates, including during index rebuilds.
	ActivityTimeKnown bool `json:"activity_time_known,omitempty"`
	// BeforeInputID keeps output from the interrupted generation before the
	// steering input even when that output becomes durable after admission.
	BeforeInputID      string                       `json:"before_input_id,omitempty"`
	FollowupQuestionID string                       `json:"followup_question_id,omitempty"`
	ID                 string                       `json:"id"`
	Sequence           uint64                       `json:"sequence"`
	Type               DisplayItemType              `json:"type"`
	Role               string                       `json:"role,omitempty"`
	Content            []DisplayContentPart         `json:"content,omitempty"`
	Subagent           *DisplaySubagent             `json:"subagent,omitempty"`
	Turn               *DisplayTurn                 `json:"turn,omitempty"`
	Approval           *DisplayApproval             `json:"approval,omitempty"`
	Interaction        *DisplayInteraction          `json:"interaction,omitempty"`
	Command            *DisplayCommand              `json:"command,omitempty"`
	Profile            *DisplayProfileChange        `json:"profile,omitempty"`
	ApprovalPolicy     *DisplayApprovalPolicyChange `json:"approval_policy,omitempty"`
	ToolExecution      *DisplayToolExecution        `json:"tool_execution,omitempty"`
	ContextUsage       *DisplayContextUsage         `json:"context_usage,omitempty"`
	Retry              *protocol.RequestRetry       `json:"retry,omitempty"`
	ContextCompaction  *DisplayContextCompaction    `json:"context_compaction,omitempty"`
	Error              string                       `json:"error,omitempty"`
	CreatedAt          time.Time                    `json:"created_at"`
	LogOffset          int64                        `json:"-"`
}

func (item DisplayItem) isDialogue() bool {
	return item.Type == DisplayItemUserMessage || item.Type == DisplayItemAssistantMessage || item.Type == DisplayItemSteeringMessage
}

type DisplayPageQuery struct {
	ContentKind  DisplayContentKind
	IncludeTools bool
	ExcludeTools bool
	Limit        int
	After        uint64
	Before       uint64
	HasAfter     bool
	HasBefore    bool
}

type DisplayPage struct {
	Items      []DisplayItem
	NextCursor string
	PrevCursor string
	HasMore    bool
}

func PageDisplayItems(items []DisplayItem, query DisplayPageQuery) DisplayPage {
	if query.ContentKind != "" || query.ExcludeTools {
		filtered := make([]DisplayItem, 0, len(items))
		for _, item := range items {
			kind := item.ContentKind()
			if query.ExcludeTools && kind == DisplayContentTool {
				continue
			}
			if query.ContentKind == "" || kind == query.ContentKind || query.IncludeTools && kind == DisplayContentTool {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	total := len(items)
	start, end := displayWindow(items, query)
	pageItems := make([]DisplayItem, end-start)
	copy(pageItems, items[start:end])

	page := DisplayPage{Items: pageItems}
	if len(pageItems) == 0 {
		return page
	}

	first := pageItems[0].Sequence
	last := pageItems[len(pageItems)-1].Sequence
	if total > 0 && first > items[0].Sequence {
		page.PrevCursor = fmt.Sprintf("%d", first)
	}
	if last < items[total-1].Sequence {
		page.NextCursor = fmt.Sprintf("%d", last)
	}
	page.HasMore = page.PrevCursor != "" || page.NextCursor != ""
	return page
}

func displayWindow(items []DisplayItem, query DisplayPageQuery) (start int, end int) {
	total := len(items)
	if total == 0 {
		return 0, 0
	}
	switch {
	case query.HasAfter:
		start = firstDisplayIndexAfter(items, query.After)
		end = min(start+query.Limit, total)
	case query.HasBefore:
		end = firstDisplayIndexAtOrAfter(items, query.Before)
		start = end - query.Limit
		if start < 0 {
			start = 0
		}
	default:
		end = total
		start = end - query.Limit
		if start < 0 {
			start = 0
		}
	}
	return start, end
}

func firstDisplayIndexAfter(items []DisplayItem, sequence uint64) int {
	for idx, item := range items {
		if item.Sequence > sequence {
			return idx
		}
	}
	return len(items)
}

func firstDisplayIndexAtOrAfter(items []DisplayItem, sequence uint64) int {
	for idx, item := range items {
		if item.Sequence >= sequence {
			return idx
		}
	}
	return len(items)
}
