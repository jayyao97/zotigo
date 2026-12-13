package workerbase

import (
	"context"

	"github.com/jayyao97/zotigo/core/session"
)

// ChildApprover binds a child runtime to its authenticated parent turn.
type ChildApprover func(context.Context, []session.DisplayPendingApproval) ([]session.DisplayApprovalDecision, error)
