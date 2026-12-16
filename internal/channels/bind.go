package channels

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Bind targets are referenced by ID or by an owner-defined alias.
const (
	sessionIDPrefix   = "sess_"
	workspaceIDPrefix = "workspace_"
)

func isBindTargetID(value string) bool {
	return strings.HasPrefix(value, sessionIDPrefix) || strings.HasPrefix(value, workspaceIDPrefix)
}

func normalizeBindAliases(aliases, previous []BindAlias) ([]BindAlias, error) {
	out := make([]BindAlias, 0, len(aliases))
	seen := map[string]bool{}
	for _, alias := range aliases {
		name, target := strings.TrimSpace(alias.Name), strings.TrimSpace(alias.Target)
		if name == "" || target == "" {
			return nil, errors.New("each bind alias needs a name and a target")
		}
		// /bind splits its words with strings.Fields, so any Unicode space,
		// such as an ideographic space, would make the alias unreachable.
		if strings.ContainsFunc(name, unicode.IsSpace) {
			return nil, errors.New("bind alias names cannot contain spaces")
		}
		if isBindTargetID(name) {
			return nil, errors.New("a bind alias name cannot look like a Session or Workspace ID")
		}
		if !isBindTargetID(target) {
			return nil, errors.New("a bind alias target must be a Session or Workspace ID")
		}
		key := strings.ToLower(name)
		if seen[key] {
			return nil, errors.New("bind alias names must be unique")
		}
		seen[key] = true
		// Clients predating alias runtimes send only name and target on every save.
		if alias.Runtime == nil {
			for _, old := range previous {
				if strings.EqualFold(name, old.Name) && target == old.Target {
					alias.Runtime = old.Runtime
					break
				}
			}
		}
		runtime, err := normalizeRuntimeDefault(alias.Runtime)
		if err != nil {
			return nil, fmt.Errorf("bind alias %q: %w", name, err)
		}
		if runtime != nil && strings.HasPrefix(target, sessionIDPrefix) {
			return nil, fmt.Errorf("bind alias %q: a session target uses its existing runtime", name)
		}
		out = append(out, BindAlias{Name: name, Target: target, Runtime: runtime})
	}
	return out, nil
}

// resolveBindTarget turns a /bind argument into a Session or Workspace ID.
// Aliases match without regard to case; IDs are used as given.
func resolveBindTarget(connection Connection, argument string) (string, bool) {
	if isBindTargetID(argument) {
		return argument, true
	}
	for _, alias := range connection.BindAliases {
		if strings.EqualFold(alias.Name, argument) {
			return alias.Target, true
		}
	}
	return "", false
}

// resolveProgressDetail applies a group's override to the connection level.
func resolveProgressDetail(connection Connection, group Conversation) string {
	if level, err := NormalizeProgressDetail(group.ProgressDetail); err == nil && group.ProgressDetail != "" {
		return level
	}
	level, _ := NormalizeProgressDetail(connection.ProgressDetail)
	return level
}

// ChannelBindTarget is a resolved /bind target. A Session target also carries
// its Workspace and the runtime the group must adopt to share it.
type ChannelBindTarget struct {
	SessionID   string
	WorkspaceID string
	Runtime     SessionRuntimeConfig
}

// BindingCommit saves the canonical snapshots while the validator still
// holds the target session lock. A validator calls it once on success.
type BindingCommit func(SessionPromptConfig, SessionRuntimeConfig) error
type bindingValidator func(context.Context, Conversation, SessionPromptConfig, SessionRuntimeConfig, BindingCommit) error

// ChannelBinder lets owners bind a group from the chat. The daemon resolves
// targets and applies the same validation as a binding saved from the client.
type ChannelBinder interface {
	ResolveChannelBindTarget(ctx context.Context, id string) (ChannelBindTarget, error)
	ValidateChannelBinding(ctx context.Context, conversation Conversation, prompt SessionPromptConfig, runtime SessionRuntimeConfig, commit BindingCommit) error
}

// CommandReplier sends a plain reply to a chat command outside the task flow.
type CommandReplier interface {
	ReplyCommand(ctx context.Context, in InboundMessage, text string) error
}

const (
	commandAllow  = "/allow"
	commandBind   = "/bind"
	commandUnbind = "/unbind"
	commandModel  = "/model"
	commandMode   = "/mode"
	commandNew    = "/new"
)

// Permission commands are reserved even for members, so an unauthorized
// attempt cannot enter an agent turn. Other commands retain their owner-only syntax.
func parseGroupCommand(connection Connection, in InboundMessage) (command, argument string, ok bool) {
	if in.ChatType != "group" || !in.MentionedBot {
		return "", "", false
	}
	fields := strings.Fields(in.Text)
	if len(fields) == 0 {
		return "", "", false
	}
	command = strings.ToLower(fields[0])
	if command != commandAllow && !slices.Contains(connection.OwnerSenderIDs, in.Sender.ID) {
		return "", "", false
	}
	switch {
	case command == commandAllow || command == commandBind || command == commandMode || command == commandNew:
		return command, strings.Join(fields[1:], " "), true
	case command == commandUnbind && len(fields) == 1:
		return command, "", true
	case command == commandModel && len(fields) <= 3:
		return command, strings.Join(fields[1:], " "), true
	}
	return "", "", false
}

// commandDedupWindow outlasts the age after which commands are dropped, so a
// redelivered command never runs twice.
const commandDedupWindow = 10 * time.Minute

// enqueueGroupCommand runs a chat's commands one at a time in arrival order
// and drops a message that was already handled.
func (s *Service) enqueueGroupCommand(connectionID string, in InboundMessage, run func()) {
	now := time.Now()
	s.commandMu.Lock()
	for id, at := range s.handledCommands {
		if now.Sub(at) > commandDedupWindow {
			delete(s.handledCommands, id)
		}
	}
	messageKey := connectionID + "\x00" + in.MessageID
	if _, seen := s.handledCommands[messageKey]; seen {
		s.commandMu.Unlock()
		return
	}
	s.handledCommands[messageKey] = now
	queueKey := connectionID + "\x00" + in.ChatID
	queue, running := s.commandQueues[queueKey]
	s.commandQueues[queueKey] = append(queue, run)
	s.commandMu.Unlock()
	if running {
		return
	}
	go func() {
		for {
			s.commandMu.Lock()
			queue := s.commandQueues[queueKey]
			if len(queue) == 0 {
				delete(s.commandQueues, queueKey)
				s.commandMu.Unlock()
				return
			}
			next := queue[0]
			s.commandQueues[queueKey] = queue[1:]
			s.commandMu.Unlock()
			next()
		}
	}()
}

var errConnectionChanged = NewChatError(nil, "the connection was reconfigured; send the command again")

// ChatError is a failure that a group command can report in the chat. Group
// members other than owners read those replies, so only the public part is
// shown; Error keeps the cause for logs and API responses.
type ChatError struct {
	public string
	cause  error
}

// NewChatError makes an error whose formatted message may be shown in the chat.
func NewChatError(cause error, format string, args ...any) error {
	return &ChatError{public: fmt.Sprintf(format, args...), cause: cause}
}

func (e *ChatError) Error() string {
	if e.cause == nil {
		return e.public
	}
	return e.public + ": " + e.cause.Error()
}

func (e *ChatError) Unwrap() error { return e.cause }

// Public is the part of the error a chat may show.
func (e *ChatError) Public() string { return e.public }

// commandFailure words a failed group command for the chat. Failures without a
// public message may name paths or internal state, so they go to the log only;
// so do the causes behind a public message.
func (s *Service) commandFailure(connectionID, action string, err error) string {
	var chatErr *ChatError
	public := errors.As(err, &chatErr)
	// The chat sees only the public part; the log keeps what it leaves out.
	if s.logger != nil && (!public || chatErr.cause != nil) {
		s.logger.Printf("channel %s: could not %s: %v", connectionID, action, err)
	}
	if public {
		return "Zotigo could not " + action + ": " + chatErr.Public() + "."
	}
	return "Zotigo could not " + action + ". The daemon log has the details."
}

// handleGroupCommand runs an owner's /bind or /unbind and replies in the chat.
// It runs without the configuration lock, because binding takes the lifecycle
// and configuration locks for writing. Its contexts end with the adapter run.
func (s *Service) handleGroupCommand(connectionID string, generation uint64, in InboundMessage, command, argument string) {
	s.mu.Lock()
	run := s.runs[connectionID]
	s.mu.Unlock()
	if !s.isRunActive(connectionID, run, generation) {
		return
	}
	ctx, cancel := context.WithTimeout(run.ctx, time.Minute)
	defer cancel()
	reply := s.runGroupCommand(ctx, connectionID, generation, in, command, argument)
	if !s.acquireRunOperation(connectionID, run) {
		return
	}
	defer run.deliveries.Done()
	replier, ok := run.adapter.(CommandReplier)
	if !ok {
		return
	}
	replyCtx, cancelReply := context.WithTimeout(run.ctx, s.deliveryTimeout)
	defer cancelReply()
	if err := replier.ReplyCommand(replyCtx, in, reply); err != nil && s.logger != nil {
		s.logger.Printf("channel %s: reply to %s: %v", connectionID, command, err)
	}
}

func (s *Service) allowGroupSenders(ctx context.Context, connectionID, chatID, argument string) string {
	var policy, reply string
	switch strings.ToLower(argument) {
	case "all":
		policy, reply = SenderPolicyAll, "Everyone in this group can now trigger Zotigo."
	case "owner":
		policy, reply = SenderPolicyOwners, "Only application owners can now trigger Zotigo in this group."
	default:
		return "Use /allow all or /allow owner."
	}
	err := s.store.setGroupSenderPolicy(ctx, connectionID, chatID, policy)
	if errors.Is(err, ErrNotFound) {
		return "This group is not bound. Use /bind first."
	}
	if err != nil {
		return s.commandFailure(connectionID, "change this group's sender policy", err)
	}
	return reply
}

func (s *Service) runGroupCommand(ctx context.Context, connectionID string, generation uint64, in InboundMessage, command, argument string) string {
	// A stop or reconfiguration that lands while the command waits must win.
	current := func() error {
		if !s.isGenerationActive(connectionID, generation) {
			return errConnectionChanged
		}
		return nil
	}
	s.configMu.Lock()
	err := current()
	if s.closed {
		err = errors.New("channel service is closed")
	}
	var connection Connection
	if err == nil {
		connection, err = s.store.GetConnection(ctx, connectionID)
	}
	if err == nil && command == commandAllow {
		defer s.configMu.Unlock()
		// Owner resolution can change while the command waits in the group queue.
		if !connection.Enabled || !slices.Contains(connection.OwnerSenderIDs, in.Sender.ID) {
			return "Only application owners can change who may trigger this group."
		}
		return s.allowGroupSenders(ctx, connectionID, in.ChatID, argument)
	}
	if err == nil {
		if err = s.store.EnsureGroupConversation(ctx, connectionID, in.ChatID); err == nil && in.ChatName != "" {
			err = s.store.PutGroupConversationName(ctx, connectionID, in.ChatID, in.ChatName)
		}
	}
	if err == nil && in.ChatMode != "" {
		err = s.store.PutGroupConversationMode(ctx, connectionID, in.ChatID, in.ChatMode)
	}
	var group Conversation
	if err == nil {
		group, err = s.store.GetConversationByScope(ctx, connectionID, in.ChatID, "")
	}
	s.configMu.Unlock()
	if err != nil {
		return s.commandFailure(connectionID, "read this group's binding", err)
	}
	switch {
	case command == commandNew:
		return s.resetSharedSession(ctx, connectionID, in, group, argument, current)
	case command == commandMode:
		if !group.Enabled || group.WorkspaceID == "" {
			return "This group is not bound. Use /bind first."
		}
		if argument == "" {
			return fmt.Sprintf("Current session mode: %s.", group.SessionStrategy)
		}
		if hint := modeUsage(group, argument, "/mode"); hint != "" {
			return hint
		}
		s.mu.Lock()
		binder, ok := s.dispatcher.(ChannelBinder)
		s.mu.Unlock()
		if !ok {
			return "Changing mode from the chat is unavailable on this daemon."
		}
		bound, err := s.updateConversation(ctx, group.ID, func(latest Conversation) (ConversationInput, error) {
			if err := bindingChangedSince(group, latest); err != nil {
				return ConversationInput{}, err
			}
			input := conversationInputFrom(latest)
			input.SessionStrategy = argument
			return input, nil
		}, binder.ValidateChannelBinding, current)
		if err != nil {
			return s.commandFailure(connectionID, "change this group's mode", err)
		}
		return describeBinding(connection, bound)
	case command == commandModel:
		return s.runModelCommand(ctx, connectionID, in, withEffectiveRuntime(connection, group), strings.Fields(argument), current)
	case command == commandBind && argument == "":
		return describeBinding(connection, group)
	case command == commandUnbind:
		if !group.Enabled && group.WorkspaceID == "" {
			return "This group is not bound."
		}
		if s.beforeUnbindWrite != nil {
			s.beforeUnbindWrite()
		}
		_, err := s.updateConversation(ctx, group.ID, func(latest Conversation) (ConversationInput, error) {
			if err := unbindConflict(group, latest); err != nil {
				return ConversationInput{}, err
			}
			input := conversationInputFrom(latest)
			input.Enabled, input.SessionID, input.WorkspaceID = false, "", ""
			return input, nil
		}, nil, current)
		if err != nil {
			return s.commandFailure(connectionID, "unbind this group", err)
		}
		return "This group is unbound. Zotigo ignores its messages until an owner runs /bind again."
	}
	args := strings.Fields(argument)
	if len(args) > 2 {
		return fmt.Sprintf("Unexpected argument %q. Use /bind <target> [shared|topic].", args[2])
	}
	argument = args[0]
	mode := ""
	if len(args) == 2 {
		mode = args[1]
		if hint := modeUsage(group, mode, "/bind "+argument); hint != "" {
			return hint
		}
	}
	targetID, ok := resolveBindTarget(connection, argument)
	if !ok {
		return fmt.Sprintf("%q is not a Session ID, Workspace ID or alias.%s", argument, aliasHint(connection))
	}
	s.mu.Lock()
	binder, ok := s.dispatcher.(ChannelBinder)
	s.mu.Unlock()
	if !ok {
		return "Binding from the chat is unavailable on this daemon."
	}
	target, err := binder.ResolveChannelBindTarget(ctx, targetID)
	if err != nil {
		return s.commandFailure(connectionID, "bind this group", err)
	}
	if target.SessionID != "" && group.ChatMode == "" {
		return modeUsage(group, SessionStrategyShared, "/bind "+argument)
	}
	if target.SessionID != "" && (mode == SessionStrategyTopic || group.ChatMode == ChatModeTopic) {
		return "An existing session requires shared mode in an ordinary group. For topic mode, bind a workspace."
	}
	bound, err := s.updateConversation(ctx, group.ID, func(latest Conversation) (ConversationInput, error) {
		if err := bindingChangedSince(group, latest); err != nil {
			return ConversationInput{}, err
		}
		// Everything but the binding comes from the latest record, so send
		// permissions tightened meanwhile stay tightened.
		input := conversationInputFrom(latest)
		input.Enabled = true
		input.WorkspaceID = target.WorkspaceID
		input.SessionID = target.SessionID
		input.SessionStrategy = mode
		if input.SessionStrategy == "" {
			input.SessionStrategy = SessionStrategyTopic
			if latest.Enabled && latest.WorkspaceID == target.WorkspaceID {
				input.SessionStrategy = latest.SessionStrategy
			}
		}
		if latest.WorkspaceID == target.WorkspaceID && input.SessionStrategy == SessionStrategyShared && target.SessionID == "" {
			input.SessionID = latest.SessionID
		}
		alias := ""
		if target.SessionID == "" && !isBindTargetID(argument) {
			alias = strings.ToLower(argument)
		}
		input.BindAlias = &alias
		if target.SessionID != "" {
			input.SessionStrategy = SessionStrategyShared
			agent, profile, model, effort := target.Runtime.Agent, target.Runtime.ProfileName, target.Runtime.Model, target.Runtime.ReasoningEffort
			input.Agent, input.ProfileName, input.Model, input.ReasoningEffort = &agent, &profile, &model, &effort
		}
		// A group that was never configured has no senders yet; start with the owners.
		if latest.SenderPolicy == SenderPolicySelected && len(normalizeIDs(latest.AllowedSenderIDs)) == 0 {
			owners := SenderPolicyOwners
			input.SenderPolicy = &owners
		}
		return input, nil
	}, binder.ValidateChannelBinding, current)
	if err != nil {
		return s.commandFailure(connectionID, "bind this group", err)
	}
	return describeBinding(connection, bound)
}

var (
	errGroupUnbound   = NewChatError(nil, "this group was unbound or disabled while the command ran")
	errBindingChanged = NewChatError(nil, "this group's binding changed while the command ran; send it again")
)

// bindingChangedSince reports whether the binding a command decided on, read
// before a slow step, is no longer the group's binding. The command then must
// not write: it would re-enable a group disabled meanwhile or replace a newer
// binding.
func bindingChangedSince(read, latest Conversation) error {
	type binding struct {
		enabled                                 bool
		workspaceID, sessionID, sessionStrategy string
	}
	if (binding{read.Enabled, read.WorkspaceID, read.SessionID, read.SessionStrategy}) == (binding{latest.Enabled, latest.WorkspaceID, latest.SessionID, latest.SessionStrategy}) {
		return nil
	}
	if read.Enabled && (!latest.Enabled || latest.WorkspaceID == "") {
		return errGroupUnbound
	}
	return errBindingChanged
}

// unbindConflict reports whether a group was rebound after /unbind read it, so
// unbinding would remove a binding the owner never saw. Any Session the group
// gained meanwhile counts, whether chosen on the Channel page or created by a
// mention, as do another Workspace, another strategy and a disabled group
// enabled again; the owner can send /unbind again. A group disabled meanwhile,
// or whose shared Session was archived, is still cleared.
func unbindConflict(read, latest Conversation) error {
	if latest.WorkspaceID == "" {
		return nil
	}
	if latest.WorkspaceID != read.WorkspaceID || latest.SessionStrategy != read.SessionStrategy ||
		(latest.SessionID != "" && latest.SessionID != read.SessionID) ||
		(!read.Enabled && latest.Enabled) {
		return errBindingChanged
	}
	return nil
}

func conversationInputFrom(c Conversation) ConversationInput {
	agent, profile, model, effort, policy := c.Agent, c.ProfileName, c.Model, c.ReasoningEffort, c.SenderPolicy
	approval := c.ApprovalPolicy
	return ConversationInput{
		preserveRuntime: true, ApprovalPolicy: &approval, DisplayName: c.DisplayName, SessionStrategy: c.SessionStrategy, SessionID: c.SessionID, WorkspaceID: c.WorkspaceID,
		Agent: &agent, ProfileName: &profile, Model: &model, ReasoningEffort: &effort, Enabled: c.Enabled, SenderPolicy: &policy,
		AllowedSenderIDs: append([]string(nil), c.AllowedSenderIDs...), AgentInstructionsMode: c.AgentInstructionsMode, AgentInstructions: c.AgentInstructions,
		ApprovalInstructionsMode: c.ApprovalInstructionsMode, ApprovalInstructions: c.ApprovalInstructions, ReviewAllTools: c.ReviewAllTools,
	}
}

func describeBinding(connection Connection, group Conversation) string {
	if !group.Enabled || group.WorkspaceID == "" {
		return "This group is not bound. An owner can mention me with /bind followed by a Session ID, Workspace ID or alias." + aliasHint(connection)
	}
	senders := map[string]string{SenderPolicyOwners: "application owners", SenderPolicyAll: "everyone in the group", SenderPolicySelected: "selected members"}[group.SenderPolicy]
	if group.SessionStrategy == SessionStrategyShared {
		if group.SessionID == "" {
			return fmt.Sprintf("Shared mode in Workspace %s. The next group mention creates the shared session.", group.WorkspaceID)
		}
		return fmt.Sprintf("This group shares Session %s (Workspace %s). Messages from %s are handled.", group.SessionID, group.WorkspaceID, senders)
	}
	return fmt.Sprintf("This group is bound to Workspace %s; each topic gets its own Session. Messages from %s are handled.", group.WorkspaceID, senders)
}

// modeUsage returns a correction users can paste directly into the same chat.
func modeUsage(group Conversation, mode, command string) string {
	if group.ChatMode == ChatModeTopic && mode != SessionStrategyTopic {
		return fmt.Sprintf("This topic group only supports topic mode. Use %s topic.", command)
	}
	if mode != SessionStrategyShared && mode != SessionStrategyTopic {
		return fmt.Sprintf("Invalid session mode %q. Use %s shared or %s topic. Binding unchanged.", mode, command, command)
	}
	if mode == SessionStrategyShared && group.ChatMode == "" {
		return "The group type could not be confirmed. Refresh the group list and try again."
	}
	return ""
}

type sharedSessionIdleGuard interface {
	GuardIdleChannelSession(ctx context.Context, sessionID string) (release func(), err error)
}

func (s *Service) resetSharedSession(ctx context.Context, connectionID string, in InboundMessage, group Conversation, argument string, current func() error) string {
	if argument != "" {
		return "Unexpected arguments. Use /new in the group's main chat."
	}
	if !group.Enabled || group.SessionStrategy != SessionStrategyShared || !in.StartsConversation {
		return "Use /new in the group's main chat in shared mode."
	}
	s.mu.Lock()
	guard, ok := s.dispatcher.(sharedSessionIdleGuard)
	s.mu.Unlock()
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	_, err := s.updateConversation(ctx, group.ID, func(latest Conversation) (ConversationInput, error) {
		if err := bindingChangedSince(group, latest); err != nil {
			return ConversationInput{}, err
		}
		input := conversationInputFrom(latest)
		if latest.SessionID != "" {
			var active bool
			if err := s.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_messages WHERE conversation_id=? AND trigger_status IN ('received','claimed','running'))`, latest.ID).Scan(&active); err != nil {
				return input, err
			}
			if active {
				return input, NewChatError(nil, "the shared session is still running; retry after it finishes")
			}
			if !ok {
				return input, NewChatError(nil, "the daemon cannot check whether the shared session is idle")
			}
			var err error
			release, err = guard.GuardIdleChannelSession(ctx, latest.SessionID)
			if err != nil {
				return input, err
			}
		}
		input.SessionID = ""
		return input, nil
	}, nil, current)
	if err != nil {
		return s.commandFailure(connectionID, "reset the shared session", err)
	}
	return "The next group mention will start a new shared session. Previous session history is preserved."
}

func aliasHint(connection Connection) string {
	if len(connection.BindAliases) == 0 {
		return ""
	}
	names := make([]string, 0, len(connection.BindAliases))
	for _, alias := range connection.BindAliases {
		names = append(names, alias.Name)
	}
	return " Aliases: " + strings.Join(names, ", ") + "."
}
