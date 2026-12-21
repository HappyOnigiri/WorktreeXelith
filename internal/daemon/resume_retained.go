package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/archive"
	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
	"github.com/HappyOnigiri/WorktreeX/internal/workspace"
)

// tryRetainedResume は呼び出し元が親 slot の排他を保持している間だけ候補を検証する。
func (m *Manager) tryRetainedResume(ctx context.Context, old state.Session, w discovery.Workspace, generation int, snapshots []state.Snapshot, agent string, pid int, opts ResumeOptions) (lease Lease, err error) {
	started := time.Now()
	reason := "leased retained worktree"
	defer func() {
		m.log.Info("retained resume evaluated", "session_id", old.ID, "slot_id", old.SlotID,
			"reused", lease.Ready, "reason", reason, "duration", time.Since(started), "error", err)
	}()

	slot, err := m.store.Slot(ctx, old.SlotID)
	if err != nil {
		return Lease{}, err
	}
	if slot.State != "SNAPSHOTTED" || slot.OwnerSessionID != old.ID || slot.Generation != generation || slot.FailureCode != "" {
		reason = "slot is not a retained snapshot owned by this session in the current workspace generation"
		return Lease{}, nil
	}
	cfg := opts.Lease.Prepare.Apply(m.Config())
	retention, _ := cfg.EndedWorktreeForWorkspace(string(w.Root))
	archivedAfter := func() string { return state.FormatTime(time.Now().Add(-retention)) }
	if retention <= 0 || old.ArchivedAt <= archivedAfter() {
		reason = "worktree retention expired"
		return Lease{}, nil
	}
	for _, repo := range w.Repositories {
		if len(cfg.RepositoryFor(string(w.Root), repo.RelativePath, string(repo.MainPath)).Prepare.Command) != 0 {
			reason = "workspace has a prepare command"
			return Lease{}, nil
		}
	}
	unsaved, err := m.store.UnsavedSubmoduleCount(ctx, slot.ID)
	if err != nil {
		return Lease{}, err
	}
	if unsaved != 0 {
		reason = "slot has unsaved submodule work"
		return Lease{}, nil
	}

	rootPath, releaseRoot, err := m.holdVerifiedRootForPath(slot.Path)
	if err != nil {
		reason = err.Error()
		return Lease{}, nil
	}
	defer releaseRoot()
	manager := m.newArchiveManager(cfg, slot)
	repos, err := m.store.SlotRepositories(ctx, slot.ID)
	if err != nil {
		return Lease{}, err
	}
	if len(repos) != len(w.Repositories) || len(snapshots) != len(repos) {
		reason = "repository set changed"
		return Lease{}, nil
	}
	if err := m.compareRetainedWorktree(ctx, &manager, slot, w, repos, snapshots); err != nil {
		if ctx.Err() != nil {
			return Lease{}, ctx.Err()
		}
		reason = err.Error()
		var mismatch retainedWorktreeMismatch
		if errors.As(err, &mismatch) {
			if protectErr := m.store.ProtectRetainedWorktree(ctx, slot.ID, old.ID, mismatch.path, mismatch.Error()); protectErr != nil {
				return Lease{}, protectErr
			}
		}
		return Lease{}, nil
	}

	// 再貸出の session ID は directory 名に使わない。短い slot ID の名前空間を消費せず、履歴が増えても衝突を避ける。
	id, err := domain.NewID()
	if err != nil {
		return Lease{}, err
	}
	token, err := state.TokenHex()
	if err != nil {
		return Lease{}, err
	}
	path := leasePath(slot.Path, w.Kind, repos)
	identity, err := m.ownedDirectoryIdentity(path)
	if err != nil {
		return Lease{}, err
	}
	expected := slot.DirIdentity
	if path != slot.Path && len(repos) == 1 {
		expected = repos[0].DirIdentity
	}
	if identity != expected {
		reason = "retained lease directory identity changed during validation"
		return Lease{}, m.store.ProtectRetainedWorktree(ctx, slot.ID, old.ID, path, reason)
	}
	if err := verifyRootDescriptorPath(rootPath, manager.Preparer.OwnedRoot); err != nil {
		reason = err.Error()
		return Lease{}, nil
	}
	if err := m.retainLease(id, path); err != nil {
		return Lease{}, err
	}
	session := state.Session{
		ID: id, SlotID: slot.ID, WorkspaceID: old.WorkspaceID, ParentSessionID: old.ID,
		AgentKind: agent, ClientPID: pid, TokenHash: state.HashToken(token), PendingAgentSessionID: opts.AgentSessionID,
	}
	m.applyLeaseAttrs(&session, opts.Lease, path)
	leased, err := m.store.LeaseRetainedSnapshot(ctx, session, archivedAfter())
	if err != nil || !leased {
		m.releaseLease(id)
		reason = "retained lease reservation rejected"
		return Lease{}, err
	}
	return m.withReadiness(Lease{
		SessionID: id, Token: token, Path: path, RootIdentity: identity,
		SourceWorkspace: string(w.Root), Ready: true, RepositoryDirs: leaseRepositoryDirs(slot.Path, path, repos), Route: RouteRestore,
	}, w), nil
}

type retainedWorktreeMismatch struct {
	path string
	err  error
}

func (m retainedWorktreeMismatch) Error() string { return fmt.Sprintf("%s: %v", m.path, m.err) }
func (m retainedWorktreeMismatch) Unwrap() error { return m.err }

func (m *Manager) compareRetainedWorktree(ctx context.Context, manager *archive.Manager, slot state.Slot, w discovery.Workspace, repos []state.SlotRepository, snapshots []state.Snapshot) error {
	p := manager.Preparer
	root, err := domain.OpenRootAt(p.OwnedRoot, slot.RelPath)
	if err != nil {
		return retainedWorktreeMismatch{slot.Path, err}
	}
	defer func() { _ = root.Close() }()
	identity, err := directoryIdentityAt(p.OwnedRoot, slot.RelPath)
	if err != nil {
		return retainedWorktreeMismatch{slot.Path, err}
	}
	if err := m.store.ValidateSlotOwnership(ctx, state.SlotOwnershipRequest{
		SlotID: slot.ID, WorkspaceID: slot.WorkspaceID, RootID: slot.RootID, RelPath: slot.RelPath,
		DirIdentity: identity, AllowedSlotStates: []string{"SNAPSHOTTED"},
	}); err != nil {
		return retainedWorktreeMismatch{slot.Path, err}
	}
	stored := make(map[string]state.SlotRepository, len(repos))
	for _, r := range repos {
		stored[r.RepositoryID] = r
	}
	saved := make(map[string]state.Snapshot, len(snapshots))
	for _, snap := range snapshots {
		saved[snap.RepositoryID] = snap
	}
	placements, err := m.store.Placements(ctx, slot.ID)
	if err != nil {
		return err
	}
	taken := make(map[string]bool, len(repos))
	for _, repo := range w.Repositories {
		r, ok := stored[string(repo.ID)]
		snapshot, exists := saved[string(repo.ID)]
		if !ok || !exists || r.State != "READY" || r.DirName != workspace.UniqueDirName(workspace.RepositoryDirName(repo, p.Config), taken) {
			return errors.New("retained repository layout differs from the current layout")
		}
		if err := m.compareRetainedRepository(ctx, manager, slot, repo, r, snapshot, placementsFor(placements, r.RepositoryID)); err != nil {
			return err
		}
	}
	if w.Kind != "multi_repository" {
		return nil
	}
	rules, err := m.rootRules(w)
	if err != nil {
		return err
	}
	rootPlacements := placementsFor(placements, "")
	if !slot.PlacementHistoryComplete {
		rootPlacements, err = workspace.RootPlacements(string(w.Root), rules)
		if err != nil {
			return err
		}
	}
	if err := workspace.ValidateRetainedLinks(root, rootPlacements); err != nil {
		return retainedWorktreeMismatch{slot.Path, err}
	}
	verified, err := m.verifyResumeWorkspaceArchive(ctx, snapshots[0].SessionID)
	if err != nil {
		return err
	}
	defer verified.close()
	if err := archive.CompareVerifiedWorkspace(ctx, verified.snapshot, p.OwnedRoot, slot.RelPath, workspaceRecoveryExclusions(repos), rules.Link...); err != nil {
		if errors.Is(err, archive.ErrSnapshotMismatch) {
			return retainedWorktreeMismatch{slot.Path, err}
		}
		return err
	}
	return nil
}

func (m *Manager) compareRetainedRepository(ctx context.Context, manager *archive.Manager, slot state.Slot, repo discovery.Repository, r state.SlotRepository, snapshot state.Snapshot, placements []state.Placement) error {
	p := manager.Preparer
	sparse, err := workspace.ReadSparseCheckout(ctx, m.git, repo)
	if err != nil {
		return err
	}
	fingerprint, err := workspace.FingerprintWithSparse(slot.Generation, r.BaseOID, repo, p.Config, sparse)
	if err != nil {
		return err
	}
	if fingerprint != r.Fingerprint {
		return fmt.Errorf("preparation conditions changed for %s", repo.RelativePath)
	}
	if err := p.ValidateRetainedWorktree(ctx, repo, r.WorktreePath, snapshot.HeadOID, slot.ID); err != nil {
		return retainedWorktreeMismatch{r.WorktreePath, err}
	}
	if err := p.ValidateRetainedSparse(ctx, r.WorktreePath, r.DirIdentity, sparse); err != nil {
		return retainedWorktreeMismatch{r.WorktreePath, err}
	}
	if !slot.PlacementHistoryComplete {
		placements, err = p.RepositoryPlacements(ctx, repo, r.BaseOID)
		if err != nil {
			return err
		}
	}
	root, err := domain.OpenRootAt(p.OwnedRoot, filepath.Join(slot.RelPath, r.DirName))
	if err != nil {
		return retainedWorktreeMismatch{r.WorktreePath, err}
	}
	defer func() { _ = root.Close() }()
	if err := workspace.ValidateRetainedLinks(root, placements); err != nil {
		return retainedWorktreeMismatch{r.WorktreePath, err}
	}
	submodules, err := m.store.SubmoduleSnapshots(ctx, snapshot.SessionID, r.RepositoryID)
	if err != nil {
		return err
	}
	if err := manager.CompareRepository(ctx, repo, r.WorktreePath, snapshot, submodules); err != nil {
		if errors.Is(err, archive.ErrSnapshotMismatch) {
			return retainedWorktreeMismatch{r.WorktreePath, err}
		}
		return err
	}
	return nil
}
