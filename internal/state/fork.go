package state

import (
	"context"
	"database/sql"
	"errors"
)

type ForkSource struct {
	SessionID, Agent, AgentSessionID string
}

var (
	ErrForkSourceReleased = errors.New("the fork source is no longer in use")
	ErrForkSourceChanged  = errors.New("the native session ID changed; select the conversation again")
	ErrForkSourceUnbound  = errors.New("the running conversation has no native session ID yet; wait for SessionStart and try again")
)

func (s *Store) ForkWorkspaceID(ctx context.Context, source ForkSource) (string, error) {
	return forkWorkspaceID(ctx, s.db, source)
}

func forkWorkspaceID(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, source ForkSource,
) (string, error) {
	var workspaceID, agent, nativeID string
	var inUse bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE(workspace_id,''),agent_kind,COALESCE(agent_session_id,''),
		state IN ('STARTING','ACTIVE','RESTORING','UNBOUND') AND lease_kind='agent'
		FROM sessions WHERE id=?`, source.SessionID).Scan(&workspaceID, &agent, &nativeID, &inUse)
	if err != nil {
		return "", err
	}
	switch {
	case agent != source.Agent:
		return "", errors.New("fork agent does not match the original session")
	case nativeID != source.AgentSessionID:
		return "", ErrForkSourceChanged
	case nativeID == "":
		return "", ErrForkSourceUnbound
	case !inUse:
		return "", ErrForkSourceReleased
	case workspaceID == "":
		return "", errors.New("the running conversation has no registered workspace")
	default:
		return workspaceID, nil
	}
}

type agentSessionBinding struct {
	kind, parent, state, pendingID, currentID string
}

func (b agentSessionBinding) forkReplacement(forkSource, agentID, replaces string) (string, error) {
	if agentID == forkSource {
		return "", errors.New("the fork must have a new native session ID")
	}
	if b.currentID == "" {
		if b.parent != "" || b.pendingID != "" || (b.state != "STARTING" && b.state != "ACTIVE") {
			return "", errors.New("the fork lease cannot register its native session")
		}
		if b.kind == "codex" && replaces != forkSource {
			return "", errors.New("Codex fork metadata does not match the requested source")
		}
		return "", nil
	}
	if b.currentID == agentID && replaces == forkSource {
		// 同じ SessionStart の再送や compact は、元の ID からの置換として扱わない。
		return "", nil
	}
	return replaces, nil
}
