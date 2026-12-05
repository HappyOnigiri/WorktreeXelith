package daemon

import (
	"context"
	"errors"

	"github.com/HappyOnigiri/WorktreeX/internal/pool"
	"github.com/HappyOnigiri/WorktreeX/internal/rpc"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

type ForkLeaseReply struct {
	Lease
	SourceReleased bool `json:"source_released,omitempty"`
}

func (m *Manager) ForkLease(ctx context.Context, p rpc.ForkLeaseParams) (ForkLeaseReply, error) {
	lease, err := m.forkLease(ctx, p)
	if errors.Is(err, state.ErrForkSourceReleased) {
		return ForkLeaseReply{SourceReleased: true}, nil
	}
	return ForkLeaseReply{Lease: lease}, err
}

func (m *Manager) forkLease(ctx context.Context, p rpc.ForkLeaseParams) (Lease, error) {
	if p.Agent != "claude" && p.Agent != "codex" {
		return Lease{}, errors.New("fork requires a Claude Code or Codex session")
	}
	if !p.Fresh && len(p.Branches) > 0 {
		return Lease{}, errors.New("--branch requires --fresh when resuming")
	}
	source := state.ForkSource{SessionID: p.WXSessionID, Agent: p.Agent, AgentSessionID: p.AgentSessionID}
	workspaceID, err := m.store.ForkWorkspaceID(ctx, source)
	if err != nil {
		return Lease{}, err
	}
	w, err := m.store.Workspace(ctx, workspaceID)
	if err != nil {
		return Lease{}, err
	}
	resolved, err := pool.ResolveBranches(ctx, m.git, w, p.Branches)
	if err != nil {
		return Lease{}, err
	}
	generation, err := m.store.WorkspaceGeneration(ctx, workspaceID)
	if err != nil {
		return Lease{}, err
	}
	// 親 ID を設定すると通常の復元として扱われ、元の native ID の移管や返却処理に影響する。
	endLease := m.beginWorkspaceLease(workspaceID)
	defer endLease()
	return m.allocate(ctx, w, resolved, generation, p.Agent, p.ClientPID, leaseAttrs{forkSource: &source}, "STARTING", "")
}
