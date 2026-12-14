package agentexecution

import (
	"bytes"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
)

type AgentRoute struct {
	ProjectID   uuid.UUID
	AgentID     uuid.UUID
	RootAgentID uuid.UUID
}

func (r AgentRoute) ref() lifecyclelock.AgentRef {
	return lifecyclelock.AgentRef{ProjectID: r.ProjectID, AgentID: r.AgentID}
}

func compareAgentRefs(a, b lifecyclelock.AgentRef) int {
	if a.ProjectID != b.ProjectID {
		return bytes.Compare(a.ProjectID[:], b.ProjectID[:])
	}
	return bytes.Compare(a.AgentID[:], b.AgentID[:])
}
