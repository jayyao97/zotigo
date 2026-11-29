package channels

import (
	"context"
	"errors"
	"strings"
)

// Defaults are configured before the target Workspace is necessarily known.
// Profile/model availability is checked again when binding and provisioning.
func normalizeRuntimeDefault(input *SessionRuntimeConfig) (*SessionRuntimeConfig, error) {
	if input == nil {
		return nil, nil
	}
	value := SessionRuntimeConfig{Agent: strings.TrimSpace(input.Agent), ProfileName: strings.TrimSpace(input.ProfileName), Model: strings.TrimSpace(input.Model), ReasoningEffort: strings.TrimSpace(input.ReasoningEffort)}
	if value == (SessionRuntimeConfig{}) {
		return nil, nil
	}
	switch value.Agent {
	case SessionAgentZotigo:
		if value.Model != "" || value.ReasoningEffort != "" {
			return nil, errors.New("model and reasoning_effort require agent codex")
		}
	case SessionAgentCodex:
		if value.ProfileName != "" {
			return nil, errors.New("profile_name is only valid for agent zotigo")
		}
		if value.Model == "" || value.ReasoningEffort == "" {
			return nil, errors.New("codex channel sessions require model and reasoning_effort")
		}
	default:
		return nil, errors.New("unsupported channel session agent")
	}
	return &value, nil
}

// Resolve inheritance on read: editing a bot or alias affects future Sessions
// even for groups bound before that edit. Session snapshots remain independent.
func configuredRuntime(connection Connection, group Conversation) (SessionRuntimeConfig, string) {
	if group.RuntimeOverride != nil {
		return *group.RuntimeOverride, "group"
	}
	if group.BindAlias != "" {
		for _, alias := range connection.BindAliases {
			if strings.EqualFold(group.BindAlias, alias.Name) && alias.Target == group.WorkspaceID && alias.Runtime != nil {
				return *alias.Runtime, "alias"
			}
		}
	}
	if connection.DefaultRuntime != nil {
		return *connection.DefaultRuntime, "connection"
	}
	return SessionRuntimeConfig{Agent: SessionAgentZotigo}, "workspace"
}

func withEffectiveRuntime(connection Connection, group Conversation) Conversation {
	group.RuntimeMode = OverrideInherit
	if group.RuntimeOverride != nil {
		group.RuntimeMode = OverrideReplace
	}
	if group.SessionID != "" || group.RootID != "" {
		group.RuntimeSource = "session"
	} else {
		runtime, source := configuredRuntime(connection, group)
		group.RuntimeSource = source
		applyRuntimeSnapshot(&group, runtime)
	}
	return group
}

// Session bindings retain their provisioning snapshot in the channel store.
// Display current session settings from the authoritative metadata instead.
type channelRuntimeReader interface {
	ChannelSessionRuntimes(context.Context, []string) (map[string]SessionRuntimeConfig, error)
}

func (s *Service) refreshBoundRuntimes(ctx context.Context, rows []Conversation) error {
	s.mu.Lock()
	reader, ok := s.dispatcher.(channelRuntimeReader)
	s.mu.Unlock()
	if !ok {
		return nil
	}
	var ids []string
	for _, row := range rows {
		if row.SessionID != "" {
			ids = append(ids, row.SessionID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	runtimes, err := reader.ChannelSessionRuntimes(ctx, ids)
	if err != nil {
		return err
	}
	for i := range rows {
		if runtime, ok := runtimes[rows[i].SessionID]; ok {
			applyRuntimeSnapshot(&rows[i], runtime)
		}
	}
	return nil
}
