package zotigod

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/config"
	zotigoworkspace "github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/channels"
	zotigoruntime "github.com/jayyao97/zotigo/internal/runtime"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

var (
	errChannelSessionBusy = channels.NewChatError(nil, "a channel can only bind an idle session")
)

const maxChannelRequestBytes = 256 << 10

func (h *handler) requireChannels(w http.ResponseWriter) bool {
	if h.channels != nil {
		return true
	}
	writeAPIError(w, http.StatusServiceUnavailable, "channels are unavailable")
	return false
}

func (h *handler) handleChannelConnections(w http.ResponseWriter, r *http.Request) {
	if !h.requireChannels(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		values, err := h.channels.ListConnections(r.Context())
		if err != nil {
			writeAPIError(w, 500, err.Error())
			return
		}
		writeAPIJSON(w, 200, map[string]any{"connections": values})
	case http.MethodPost:
		var input channels.ConnectionInput
		if err := readRequiredLimitedJSON(r, &input, maxChannelRequestBytes); err != nil {
			writeAPIError(w, 400, fmt.Sprintf("decode request: %v", err))
			return
		}
		value, err := h.channels.PutConnection(r.Context(), sessionlog.NewID("channel"), input)
		if err != nil {
			writeAPIError(w, 400, err.Error())
			return
		}
		writeAPIJSON(w, 201, value)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeAPIError(w, 405, "method not allowed")
	}
}

func (h *handler) handleChannelConnection(w http.ResponseWriter, r *http.Request, id string) {
	if !h.requireChannels(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		value, err := h.channels.GetConnection(r.Context(), id)
		if err != nil {
			h.writeChannelError(w, err)
			return
		}
		writeAPIJSON(w, 200, value)
	case http.MethodPut:
		var input channels.ConnectionInput
		if err := readRequiredLimitedJSON(r, &input, maxChannelRequestBytes); err != nil {
			writeAPIError(w, 400, fmt.Sprintf("decode request: %v", err))
			return
		}
		value, err := h.channels.PutConnection(r.Context(), id, input)
		if err != nil {
			writeAPIError(w, 400, err.Error())
			return
		}
		writeAPIJSON(w, 200, value)
	case http.MethodDelete:
		if err := h.channels.DeleteConnection(r.Context(), id); err != nil {
			h.writeChannelError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, PUT, DELETE")
		writeAPIError(w, 405, "method not allowed")
	}
}

func (h *handler) handleChannelGroups(w http.ResponseWriter, r *http.Request, id string) {
	if !h.requireChannels(w) {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	groups, err := h.channels.ListGroups(r.Context(), id)
	if err != nil {
		h.writeChannelError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"groups": groups})
}

func (h *handler) handleChannelGroupMembers(w http.ResponseWriter, r *http.Request, id string) {
	if !h.requireChannels(w) {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	members, err := h.channels.ListGroupMembers(r.Context(), id, strings.TrimSpace(r.PathValue("chat_id")))
	if err != nil {
		h.writeChannelError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"members": members})
}

func (h *handler) handleChannelConversations(w http.ResponseWriter, r *http.Request) {
	if !h.requireChannels(w) {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeAPIError(w, 405, "method not allowed")
		return
	}
	values, err := h.channels.ListConversations(r.Context(), strings.TrimSpace(r.URL.Query().Get("connection_id")))
	if err != nil {
		writeAPIError(w, 500, err.Error())
		return
	}
	writeAPIJSON(w, 200, map[string]any{"conversations": values})
}

func (h *handler) handleChannelConversation(w http.ResponseWriter, r *http.Request, id string) {
	if !h.requireChannels(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		value, err := h.channels.GetConversation(r.Context(), id)
		if err != nil {
			h.writeChannelError(w, err)
			return
		}
		writeAPIJSON(w, 200, value)
	case http.MethodPut:
		var input channels.ConversationInput
		if err := readRequiredLimitedJSON(r, &input, maxChannelRequestBytes); err != nil {
			writeAPIError(w, 400, fmt.Sprintf("decode request: %v", err))
			return
		}
		value, err := h.channels.PutConversationValidated(r.Context(), id, input, h.ValidateChannelBinding)
		if err != nil {
			if errors.Is(err, channels.ErrNotFound) {
				h.writeChannelError(w, err)
			} else {
				writeAPIError(w, 400, err.Error())
			}
			return
		}
		writeAPIJSON(w, 200, value)
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeAPIError(w, 405, "method not allowed")
	}
}

// ValidateChannelBinding checks a group or topic binding against the Workspace
// or Session it names and commits the canonical prompt and runtime under lock.
func (h *handler) ValidateChannelBinding(ctx context.Context, conversation channels.Conversation, prompt channels.SessionPromptConfig, runtime channels.SessionRuntimeConfig, commit channels.BindingCommit) error {
	if strings.TrimSpace(conversation.SessionID) == "" {
		if conversation.RootID == "" {
			if err := h.validateChannelWorkspaceBinding(ctx, conversation.WorkspaceID, runtime); err != nil {
				return err
			}
		}
		return commit(prompt, runtime)
	}
	unlock := h.sessionOps.lock(conversation.SessionID)
	defer unlock()
	if err := h.checkChannelWorkspace(ctx, conversation.SessionID, conversation.WorkspaceID); err != nil {
		return err
	}
	return h.validateChannelSessionBinding(ctx, conversation.SessionID, runtime, commit)
}

func (h *handler) checkChannelWorkspace(ctx context.Context, id, workspaceID string) error {
	if h.catalog == nil {
		return errors.New("workspace catalog is unavailable")
	}
	org, err := h.catalog.GetSessionOrganization(ctx, id)
	if err != nil || workspaceID == "" || org.WorkspaceID == nil || *org.WorkspaceID != workspaceID || org.EffectiveArchived() {
		return channels.NewChatError(nil, "bound session must belong to the selected workspace")
	}
	return nil
}

// ResolveChannelBindTarget resolves the ID in an owner's /bind command.
func (h *handler) ResolveChannelBindTarget(ctx context.Context, id string) (channels.ChannelBindTarget, error) {
	if h.catalog == nil {
		return channels.ChannelBindTarget{}, errors.New("workspace catalog is unavailable")
	}
	if strings.HasPrefix(id, "workspace_") {
		if _, err := h.catalog.GetWorkspace(ctx, id); err != nil {
			return channels.ChannelBindTarget{}, channels.NewChatError(nil, "workspace %s was not found", id)
		}
		return channels.ChannelBindTarget{WorkspaceID: id}, nil
	}
	if h.store == nil {
		return channels.ChannelBindTarget{}, errors.New("session store is unavailable")
	}
	stored, err := h.store.Get(ctx, id)
	if err != nil || stored == nil {
		return channels.ChannelBindTarget{}, channels.NewChatError(nil, "session %s was not found", id)
	}
	organization, err := h.catalog.GetSessionOrganization(ctx, id)
	if err != nil || organization.WorkspaceID == nil || *organization.WorkspaceID == "" {
		return channels.ChannelBindTarget{}, channels.NewChatError(nil, "session %s does not belong to a workspace", id)
	}
	target := channels.ChannelBindTarget{SessionID: id, WorkspaceID: *organization.WorkspaceID, Runtime: channels.SessionRuntimeConfig{Agent: stored.Agent}}
	switch zotigoruntime.AgentKind(stored.Agent) {
	case zotigoruntime.AgentCodex:
		target.Runtime.Model, target.Runtime.ReasoningEffort = stored.Model, stored.ReasoningEffort
	default:
		target.Runtime.ProfileName = stored.ProfileName
	}
	return target, nil
}

func (h *handler) validateChannelWorkspaceBinding(ctx context.Context, workspaceID string, runtime channels.SessionRuntimeConfig) error {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" {
		return nil
	}
	if h.catalog == nil {
		return errors.New("workspace catalog is unavailable")
	}
	workspace, err := h.catalog.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return fmt.Errorf("load channel workspace: %w", err)
	}
	if workspace.Status != zotigoworkspace.WorkspaceStatusReady {
		return channels.NewChatError(nil, "channel workspace is not ready")
	}
	switch zotigoruntime.AgentKind(runtime.Agent) {
	case zotigoruntime.AgentZotigo:
		appConfig, err := config.NewManager().LoadForDir(workspace.RootPath)
		if err != nil {
			return channels.NewChatError(err, "the Workspace configuration could not be loaded")
		}
		if _, _, err := appConfig.ResolveProfile(runtime.ProfileName); err != nil {
			// The cause can name configuration paths; the chat sees the summary.
			if strings.TrimSpace(runtime.ProfileName) == "" {
				return channels.NewChatError(err, "the Workspace has no usable default profile")
			}
			return channels.NewChatError(err, "profile %q is not usable in the Workspace", strings.TrimSpace(runtime.ProfileName))
		}
	case zotigoruntime.AgentCodex:
		if _, err := h.runtimes.adapter(zotigoruntime.AgentCodex); err != nil {
			return channels.NewChatError(err, "codex is unavailable")
		}
		if h.store == nil || h.sessionStoreRoot() == "" {
			return channels.NewChatError(nil, "codex sessions require persistent session storage")
		}
		if err := h.validateCodexSettings(ctx, runtime.Model, runtime.ReasoningEffort); err != nil {
			return err
		}
	default:
		return errors.New("unsupported channel session agent")
	}
	return nil
}

// GuardIdleChannelSession keeps a desktop turn from starting between the idle
// check and retiring the current shared binding.
func (h *handler) GuardIdleChannelSession(ctx context.Context, sessionID string) (func(), error) {
	unlock := h.sessionOps.lock(sessionID)
	live, found := h.registry.Get(sessionID)
	items, exists, err := h.items.LoadItems(ctx, sessionID)
	if err != nil || !exists {
		unlock()
		if err != nil {
			return nil, err
		}
		return nil, channels.NewChatError(nil, "shared session history is unavailable")
	}
	if (found && (live.Working || live.State != SessionStateCreated && live.State != SessionStateOffline && live.State != SessionStateRunning)) || requireIdleSession(items) != nil || sessionlog.HasPendingHumanRequest(items) || h.workers.HasBackgroundTerminals(sessionID) || h.subagents.busy(sessionID) {
		unlock()
		return nil, channels.NewChatError(nil, "the shared session is still running; retry after it finishes")
	}
	return unlock, nil
}

func (h *handler) validateChannelSessionBinding(ctx context.Context, sessionID string, runtime channels.SessionRuntimeConfig, commit channels.BindingCommit) error {
	if h.store == nil {
		return errors.New("session store is unavailable")
	}
	stored, err := h.store.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return fmt.Errorf("load bound session: %w", err)
	}
	if stored == nil {
		return channels.NewChatError(nil, "bound session not found")
	}
	canonicalRuntime := channels.SessionRuntimeConfig{Agent: stored.Agent}
	switch zotigoruntime.AgentKind(stored.Agent) {
	case zotigoruntime.AgentZotigo:
		canonicalRuntime.ProfileName = stored.ProfileName
	case zotigoruntime.AgentCodex:
		canonicalRuntime.Model = stored.Model
		canonicalRuntime.ReasoningEffort = stored.ReasoningEffort
	}
	if zotigoruntime.AgentKind(stored.Agent) != zotigoruntime.AgentKind(runtime.Agent) {
		return channels.NewChatError(nil, "bound session agent does not match the channel runtime")
	}
	if zotigoruntime.AgentKind(stored.Agent) == zotigoruntime.AgentZotigo && runtime.ProfileName != "" && stored.ProfileName != runtime.ProfileName {
		return channels.NewChatError(nil, "bound session profile does not match the channel runtime")
	}
	if zotigoruntime.AgentKind(stored.Agent) == zotigoruntime.AgentCodex && (stored.Model != runtime.Model || stored.ReasoningEffort != runtime.ReasoningEffort) {
		return channels.NewChatError(nil, "bound session Codex settings do not match the channel runtime")
	}
	if stored.ApprovalPolicy != agent.ApprovalPolicyAuto && stored.ApprovalPolicy != agent.ApprovalPolicyBypass {
		return channels.NewChatError(nil, "unsupported channel approval policy")
	}
	if live, ok := h.registry.Get(stored.ID); ok {
		if live.Working || (live.State != SessionStateCreated && live.State != SessionStateOffline && live.State != SessionStateRunning) {
			return errChannelSessionBusy
		}
	}
	items, exists, err := h.items.LoadItems(ctx, stored.ID)
	if err != nil {
		return fmt.Errorf("load bound session history: %w", err)
	}
	if !exists {
		return errors.New("bound session history not found")
	}
	if err := requireIdleSession(items); err != nil || h.subagents.busy(sessionID) || h.workers.HasBackgroundTerminals(sessionID) {
		return errChannelSessionBusy
	}
	prompt := channels.SessionPromptConfig{
		ApprovalPolicy: string(stored.ApprovalPolicy), AgentInstructions: stored.PromptConfig.AgentInstructions,
		ApprovalInstructions: stored.PromptConfig.ApprovalInstructions, ReviewAllTools: stored.PromptConfig.ReviewAllTools,
	}
	if stored.Capabilities.ChannelRestricted() {
		return commit(prompt, canonicalRuntime)
	}
	stored.Capabilities.ChannelManaged = true
	// Put can fail after writing the authoritative JSON but before indexing
	// it. Restore the marker on either a partial write or a failed binding.
	if err = h.store.Put(ctx, stored); err != nil {
		err = fmt.Errorf("prepare bound Channel session: %w", err)
	} else {
		err = commit(prompt, canonicalRuntime)
	}
	if err != nil {
		stored.Capabilities.ChannelManaged = false
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if rollbackErr := h.store.Put(rollbackCtx, stored); rollbackErr != nil {
			return errors.Join(err, fmt.Errorf("restore Channel capabilities: %w", rollbackErr))
		}
		return err
	}
	// Restart an idle worker only once the binding has been committed.
	if h.workers != nil {
		h.workers.CloseAsync(stored.ID)
	}
	return nil
}

func (h *handler) handleChannelMessages(w http.ResponseWriter, r *http.Request, id string) {
	if !h.requireChannels(w) {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeAPIError(w, 405, "method not allowed")
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			limit = parsed
		}
	}
	if _, err := h.channels.GetConversation(r.Context(), id); err != nil {
		h.writeChannelError(w, err)
		return
	}
	values, err := h.channels.ListMessages(r.Context(), id, limit)
	if err != nil {
		writeAPIError(w, 500, err.Error())
		return
	}
	writeAPIJSON(w, 200, map[string]any{"messages": values})
}

func (h *handler) writeChannelError(w http.ResponseWriter, err error) {
	if errors.Is(err, channels.ErrConnectionBound) {
		writeAPIError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, channels.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "channel resource not found")
		return
	}
	writeAPIError(w, http.StatusInternalServerError, err.Error())
}
