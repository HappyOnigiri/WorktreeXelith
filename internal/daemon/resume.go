package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/archive"
	"github.com/HappyOnigiri/WorktreeX/internal/config"
	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/pool"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
	"github.com/HappyOnigiri/WorktreeX/internal/workspace"
)

func (m *Manager) resumeRestoreJob(ctx context.Context, sessionID string) error {
	s, err := m.store.SessionByID(ctx, sessionID)
	if err != nil {
		return err
	}
	if s.ParentSessionID == "" {
		return errors.New("restore session has no parent snapshot")
	}
	parent, err := m.store.SessionByID(ctx, s.ParentSessionID)
	if err != nil {
		return err
	}
	snapshots, err := m.store.Snapshots(ctx, s.ParentSessionID)
	if err != nil {
		return err
	}
	if parent.State == "RELEASING" || parent.State == "SNAPSHOTTING" {
		parentSlot, slotErr := m.store.Slot(ctx, parent.SlotID)
		if slotErr != nil {
			return slotErr
		}
		if parentSlot.State == "FAILED" || parentSlot.State == "QUARANTINED" {
			_ = m.store.SetSlotState(ctx, s.SlotID, []string{"RESTORING"}, "QUARANTINED", "SNAPSHOT_UNAVAILABLE")
			return fmt.Errorf("parent snapshot job failed with slot state %s", parentSlot.State)
		}
		return dependencyPendingError{errors.New("parent snapshot is still being archived")}
	}
	if !snapshotsUsable(snapshots, time.Now()) {
		_ = m.store.SetSlotState(ctx, s.SlotID, []string{"RESTORING"}, "QUARANTINED", "SNAPSHOT_UNAVAILABLE")
		return errors.New("parent recovery snapshot is expired or incomplete")
	}
	w, err := m.store.SessionWorkspace(ctx, s.ParentSessionID)
	if err != nil {
		return err
	}
	usable, err := m.recoveryUsable(ctx, s.ParentSessionID, w, snapshots, time.Now())
	if err != nil || !usable {
		_ = m.store.SetSlotState(ctx, s.SlotID, []string{"RESTORING"}, "QUARANTINED", "SNAPSHOT_UNAVAILABLE")
		if err != nil {
			return fmt.Errorf("validate parent recovery snapshot: %w", err)
		}
		return errors.New("parent recovery snapshot is expired or incomplete")
	}
	repos, err := m.store.SlotRepositories(ctx, s.SlotID)
	if err != nil {
		return err
	}
	by := map[string]state.Snapshot{}
	for _, snapshot := range snapshots {
		by[snapshot.RepositoryID] = snapshot
	}
	if len(repos) == 0 {
		resolved := make([]pool.Resolved, 0, len(w.Repositories))
		for _, repo := range w.Repositories {
			snapshot, ok := by[string(repo.ID)]
			if !ok {
				_ = m.store.SetSlotState(ctx, s.SlotID, []string{"RESTORING"}, "QUARANTINED", "SNAPSHOT_INCOMPLETE")
				return fmt.Errorf("snapshot missing repository %s", repo.RelativePath)
			}
			resolved = append(resolved, pool.Resolved{Repository: repo, RequestedRef: snapshot.HeadRef, OID: snapshot.HeadOID})
		}
		slot, err := m.store.Slot(ctx, s.SlotID)
		if err != nil {
			return err
		}
		repos, err = m.slotRepos(ctx, slot.Path, w, resolved, slot.Generation, nil, config.PrepareOverride{})
		if err != nil {
			return err
		}
		for i := range repos {
			repos[i].State = "RESTORING"
		}
		if err := m.store.AddRestoringRepositories(ctx, s.SlotID, repos); err != nil {
			return err
		}
	}
	resolved, err := m.resolvedFromStored(ctx, w, repos)
	if err != nil {
		return err
	}
	return m.restoreSlot(ctx, s.SlotID, w, resolved, repos, by)
}

// verifiedWorkspaceArchive は復元 worker が持つ、検証済み workspace archive と pin した root descriptor の寿命である。
type verifiedWorkspaceArchive struct {
	snapshot *archive.VerifiedWorkspaceSnapshot
	release  func()
}

func (v *verifiedWorkspaceArchive) close() {
	if v == nil {
		return
	}
	_ = v.snapshot.Close()
	if v.release != nil {
		v.release()
	}
}

// openVerifiedWorkspaceArchive は RESTORE 予約で GC 保護を得た後に、workspace archive の完全性を 1 度だけ検証する。
// target への変更を始める前に呼ぶ契約であり、失敗した slot はここで隔離する。
func (m *Manager) openVerifiedWorkspaceArchive(ctx context.Context, id string) (*verifiedWorkspaceArchive, error) {
	session, err := m.store.SessionByID(ctx, id)
	if err != nil {
		return nil, err
	}
	verified, err := m.verifyResumeWorkspaceArchive(ctx, session.ParentSessionID)
	if err != nil {
		m.quarantineWorkspaceArchiveFailure(ctx, id, err)
	}
	return verified, err
}

func (m *Manager) verifyResumeWorkspaceArchive(ctx context.Context, parentID string) (*verifiedWorkspaceArchive, error) {
	rootSnapshot, found, err := m.store.WorkspaceSnapshot(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("multi-repository recovery snapshot has no workspace root archive")
	}
	archiveRoot, ok := m.rootForPath(rootSnapshot.ArchivePath)
	if !ok {
		return nil, errors.New("workspace root recovery paths are outside known wx roots")
	}
	archiveRootHandle, closeArchiveRoot, err := m.existingRootDescriptor(archiveRoot)
	if err != nil {
		return nil, fmt.Errorf("open workspace archive root: %w", err)
	}
	verified, err := archive.OpenVerifiedWorkspaceSnapshotAt(ctx, archiveRoot, archiveRootHandle, rootSnapshot, time.Now())
	if err != nil {
		closeArchiveRoot()
		return nil, fmt.Errorf("verify workspace root snapshot: %w", err)
	}
	return &verifiedWorkspaceArchive{snapshot: verified, release: closeArchiveRoot}, nil
}

// quarantineWorkspaceArchiveFailure は workspace archive の検証・展開の失敗を隔離する。
// 破損・置換・読み取り障害は専用 code で表し、recovery=unavailable を付けないことで自動 fresh 再開へ倒さない。
func (m *Manager) quarantineWorkspaceArchiveFailure(ctx context.Context, id string, err error) {
	code := "RESTORE_FAILED"
	if errors.Is(err, archive.ErrWorkspaceSnapshotIntegrity) {
		code = "SNAPSHOT_CORRUPT"
	}
	_ = m.store.SetSlotState(ctx, id, []string{"RESTORING"}, "QUARANTINED", code)
}

func (m *Manager) restoreSlot(ctx context.Context, id string, w discovery.Workspace, resolved []pool.Resolved, repos []state.SlotRepository, snaps map[string]state.Snapshot) error {
	slotState, err := m.store.Slot(ctx, id)
	if err != nil {
		return err
	}
	if slotState.State == "READY" || slotState.State == "LEASED" {
		return nil
	}
	if slotState.State != "RESTORING" {
		return fmt.Errorf("slot %s cannot be restored from %s", id, slotState.State)
	}
	releaseRoot, err := m.holdRootForPath(slotState.Path)
	if err != nil {
		m.quarantineOwnershipFailure(id, []string{"RESTORING"}, err)
		return err
	}
	defer releaseRoot()
	preparer := m.newPreparer(m.Config(), slotState)
	ctx, releaseSlot, err := preparer.LockSlot(ctx)
	if err != nil {
		return err
	}
	defer releaseSlot()
	archiveManager := m.newArchiveManager(m.Config(), slotState)
	// 復元でも post-checkout の出力を捨てない。復元は準備ではないので計測は積まず、warn と詳細ログだけを残す。
	notices := &workspace.PrepareNotices{}
	submodules := &workspace.SubmoduleOutcomes{}
	archiveManager.Preparer.Notices, archiveManager.Preparer.SubmoduleOutcomes = notices, submodules
	recordedDiagnostics := false
	defer func() {
		if !recordedDiagnostics {
			m.recordPrepareNotices(notices.Notices())
			m.recordPrepareSubmodules(submodules)
		}
	}()
	// clean base の worktree add と LFS smudge が始まる前に容量を確認する。
	// 不足時は RESTORING を FAILED として残し、restore 経路の通常の隔離処理へ
	// 落とさない。空きを作った後に retry-standby と同じ再実行経路を使える。
	capacityReport, err := m.enforcePrepareCapacity(ctx, slotState, w, resolved, repos, m.Config())
	if err != nil {
		return err
	}
	archiveManager.Preparer.LFSObjects = lfsObjectsByRepository(capacityReport)
	// multi-repository の workspace archive は、repository の復元で target を変え始めるより前に 1 度だけ検証する。
	// 検証済み descriptor をそのまま展開へ渡すため、path からの再 open と再 hash は行わない。
	var verifiedWorkspace *verifiedWorkspaceArchive
	if w.Kind == "multi_repository" {
		verifiedWorkspace, err = m.openVerifiedWorkspaceArchive(ctx, id)
		if err != nil {
			return err
		}
		defer verifiedWorkspace.close()
	}
	if len(repos) != len(resolved) {
		return errors.New("restore repository metadata does not match resolved workspace")
	}
	if err := m.runRepositoryRestores(ctx, w, len(resolved), func(ctx context.Context, i int) error {
		r := resolved[i]
		started := time.Now()
		err := m.restoreRepository(ctx, &archiveManager, id, w, r, repos[i], snaps[string(r.Repository.ID)])
		m.log.Info("repository restore finished", "slot_id", id, "repository", r.Repository.RelativePath, "duration", time.Since(started), "error", err)
		return err
	}); err != nil {
		m.recordRepositoryRestoreFailure(ctx, id, err)
		return err
	}
	if w.Kind == "multi_repository" {
		slot, err := m.store.Slot(ctx, id)
		if err != nil {
			return err
		}
		dirIdentity, identityErr := m.ownedDirectoryIdentity(slot.Path)
		if identityErr != nil {
			m.quarantineOwnershipFailure(id, []string{"RESTORING"}, fmt.Errorf("%w: read slot directory identity: %w", state.ErrOwnership, identityErr))
			return identityErr
		}
		if err := m.store.ValidateSlotOwnership(context.Background(), state.SlotOwnershipRequest{SlotID: id, WorkspaceID: slot.WorkspaceID, RootID: slot.RootID, RelPath: slot.RelPath, DirIdentity: dirIdentity, AllowedSlotStates: []string{"RESTORING"}}); err != nil {
			if errors.Is(err, state.ErrOwnership) {
				_ = m.store.SetSlotState(context.Background(), id, []string{"RESTORING"}, "QUARANTINED", "WORKTREE_OWNERSHIP_UNCERTAIN")
			}
			return err
		}
		rootRules, err := m.rootRules(w)
		if err != nil {
			return err
		}
		if err := m.materializeWorkspaceRoot(string(w.Root), slot.Path, rootRules); err != nil {
			if errors.Is(err, state.ErrOwnership) {
				_ = m.store.SetSlotState(context.Background(), id, []string{"RESTORING"}, "QUARANTINED", "WORKTREE_OWNERSHIP_UNCERTAIN")
			} else {
				_ = m.store.SetSlotState(ctx, id, []string{"RESTORING"}, "FAILED", "ROOT_MATERIALIZATION_FAILED")
			}
			return err
		}
		targetRoot, targetOK := m.rootForPath(slot.Path)
		if !targetOK {
			_ = m.store.SetSlotState(ctx, id, []string{"RESTORING"}, "QUARANTINED", "SNAPSHOT_INCOMPLETE")
			return errors.New("workspace root recovery paths are outside known wx roots")
		}
		targetRootHandle, closeTargetRoot, targetRootErr := m.existingRootDescriptor(targetRoot)
		if targetRootErr != nil {
			_ = m.store.SetSlotState(ctx, id, []string{"RESTORING"}, "QUARANTINED", "SNAPSHOT_INCOMPLETE")
			return fmt.Errorf("open workspace restore target root: %w", targetRootErr)
		}
		defer closeTargetRoot()
		if err := archive.RestoreVerifiedWorkspace(ctx, verifiedWorkspace.snapshot, slot.Path, targetRoot, targetRootHandle, workspaceRecoveryExclusions(repos), rootRules.Link...); err != nil {
			m.quarantineWorkspaceArchiveFailure(ctx, id, err)
			return fmt.Errorf("restore workspace root: %w", err)
		}
	}
	// READY が見えた時点で復元の診断も読めるよう、状態遷移より前にログへ確定する。
	m.recordPrepareNotices(notices.Notices())
	m.recordPrepareSubmodules(submodules)
	recordedDiagnostics = true
	if _, _, err = m.store.FinishPreparationWithRelease(ctx, id); err != nil {
		return err
	}
	m.scheduleSlotUsageMeasurement(id)
	return nil
}

func (m *Manager) ResumeStatus(ctx context.Context, oldID string) (map[string]any, error) {
	old, err := m.store.SessionByID(ctx, oldID)
	if err != nil {
		return nil, err
	}
	snaps, err := m.store.Snapshots(ctx, oldID)
	if err != nil {
		return nil, err
	}
	pending := old.State == "RELEASING" || old.State == "SNAPSHOTTING"
	expired := old.State == "EXPIRED"
	if !pending && !expired && !sessionInUse(old.State) {
		w, err := m.store.SessionWorkspace(ctx, oldID)
		if err != nil {
			return nil, err
		}
		usable, err := m.recoveryUsable(ctx, oldID, w, snaps, time.Now())
		if err != nil {
			return nil, err
		}
		expired = !usable
	}
	// integrity は archive 本文を読まないことを client へ明示する。復元の完全性は RESTORE worker が判定する。
	return map[string]any{"wx_session_id": old.ID, "agent": old.AgentKind, "agent_session_id": old.AgentSessionID, "state": old.State, "expired": expired, "pending": pending, "integrity": resumeIntegrityNotChecked, "workspace_id": old.WorkspaceID}, nil
}

// resumeIntegrityNotChecked は ResumeStatus が archive 本文を検証していないことを表す。
const resumeIntegrityNotChecked = "not_checked"

func snapshotsUsable(snaps []state.Snapshot, at time.Time) bool {
	if len(snaps) == 0 {
		return false
	}
	for _, snapshot := range snaps {
		expires, err := time.Parse(time.RFC3339Nano, snapshot.ExpiresAt)
		if err != nil || !expires.After(at) || snapshot.Status != "ARCHIVED" {
			return false
		}
	}
	return true
}

// recoveryUsable は snapshot が復元の材料として揃っているかだけを返す軽量な確認である。
// archive 本文は読まないため、内容が壊れていないことは保証しない。完全性は復元 worker が 1 度だけ検証する。
// DB・path・権限の失敗はここで返し、成功へ握りつぶさない。
func (m *Manager) recoveryUsable(ctx context.Context, sessionID string, w discovery.Workspace, snapshots []state.Snapshot, at time.Time) (bool, error) {
	if !snapshotsUsable(snapshots, at) {
		return false, nil
	}
	if w.Kind != "multi_repository" {
		return true, nil
	}
	rootSnapshot, found, err := m.store.WorkspaceSnapshot(ctx, sessionID)
	if err != nil || !found {
		return false, err
	}
	root, ok := m.rootForPath(rootSnapshot.ArchivePath)
	if !ok {
		return false, errors.New("workspace snapshot archive is outside known wx roots")
	}
	owner, releaseOwner, err := m.existingRootDescriptor(root)
	if err != nil {
		return false, fmt.Errorf("open workspace snapshot owner: %w", err)
	}
	defer releaseOwner()
	if err := archive.ValidateWorkspaceSnapshotMetadataAt(root, owner, rootSnapshot, at); err != nil {
		if errors.Is(err, archive.ErrWorkspaceSnapshotExpired) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// workspaceRecoveryExclusions は常に除外するpathだけを返す。link ruleはここに載せない。
// ruleを読み直して除外を決めると、貸出中のrule変更でslot内の実体がtarから落ちて作業が消えるためである。
// 除外のauthorityはsnapshot側が「slot内でsymlinkだったか」、復元側が「archiveにその pathがあるか」で、archive packageが判定する。
func workspaceRecoveryExclusions(repos []state.SlotRepository) []string {
	// bundle root内のworktreeとslot markerをsnapshot/prune対象から外す。
	// source相対pathではなくslot_repositories.dir_nameを使わないとnested repositoryを消し得る。
	// 復元では現在のslotのrepositoryから算出する必要がある。archive由来にすると、snapshot後に追加したworktree dirをpruneが消す。
	excluded := make([]string, 0, 2*len(repos))
	for _, repository := range repos {
		if repository.DirName == "" {
			continue
		}
		excluded = append(excluded, repository.DirName, workspace.OwnershipMarkerName(repository.RepositoryID))
	}
	return excluded
}

type ResumeOptions struct {
	AgentSessionID string
	Branches       []string
	// Lease は wx shell --resume / wx run --resume の貸出属性である。
	// zero 値なら従来の agent 起動としての復元になる。
	Lease leaseAttrs
}

func (m *Manager) Resume(ctx context.Context, oldID, agent string, pid int, fresh bool, options ...ResumeOptions) (Lease, error) {
	var opts ResumeOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if !fresh && len(opts.Branches) > 0 {
		return Lease{}, errors.New("--branch requires --fresh when resuming")
	}
	old, err := m.store.SessionByID(ctx, oldID)
	if err != nil {
		return Lease{}, err
	}
	if agent == "" {
		agent = old.AgentKind
	}
	if !resumeAgentMatches(agent, old.AgentKind, opts.Lease.Kind, old.LeaseKind) {
		return Lease{}, errors.New("resume agent does not match the original session")
	}
	if sessionInUse(old.State) {
		return Lease{}, errors.New("session has not been released yet")
	}
	snaps, err := m.store.Snapshots(ctx, oldID)
	if err != nil {
		return Lease{}, err
	}
	if old.State == "RELEASING" || old.State == "SNAPSHOTTING" {
		old, snaps, err = m.waitForSnapshot(ctx, oldID)
		if err != nil {
			return Lease{}, err
		}
	}
	ctx, unlockWorkspace, err := m.lockWorkspaceRecovery(ctx, old.WorkspaceID)
	if err != nil {
		return Lease{}, err
	}
	defer unlockWorkspace()
	usable := false
	var archivedWorkspace discovery.Workspace
	if !fresh && old.State != "EXPIRED" {
		slot, err := m.store.Slot(ctx, old.SlotID)
		if err != nil {
			return Lease{}, err
		}
		var unlock func()
		ctx, unlock, err = m.newPreparer(m.Config(), slot).LockSlot(ctx)
		if err != nil {
			return Lease{}, err
		}
		defer unlock()
		if err := m.store.CheckResumeInProgress(ctx, oldID); err != nil {
			return Lease{}, err
		}
		archivedWorkspace, err = m.store.SessionWorkspace(ctx, oldID)
		if err != nil {
			return Lease{}, err
		}
		usable, err = m.recoveryUsable(ctx, oldID, archivedWorkspace, snaps, time.Now())
		if err != nil {
			return Lease{}, fmt.Errorf("validate recovery snapshot: %w", err)
		}
	}
	if fresh || old.State == "EXPIRED" || !usable {
		if !fresh {
			return Lease{}, errors.New("session snapshot is EXPIRED; confirmation is required before creating a workspace from the current base " + RecoveryUnavailableMarker)
		}
		w, err := m.store.Workspace(ctx, old.WorkspaceID)
		if err != nil {
			return Lease{}, err
		}
		resolved, err := pool.ResolveBranches(ctx, m.git, w, opts.Branches)
		if err != nil {
			return Lease{}, err
		}
		generation, err := m.store.WorkspaceGeneration(ctx, string(w.ID))
		if err != nil {
			return Lease{}, err
		}
		return m.allocate(ctx, w, resolved, generation, agent, pid, opts.Lease, "STARTING", oldID)
	}
	w := archivedWorkspace
	resolved := make([]pool.Resolved, 0, len(w.Repositories))
	for _, repo := range w.Repositories {
		var found *state.Snapshot
		for i := range snaps {
			if snaps[i].RepositoryID == string(repo.ID) {
				found = &snaps[i]
				break
			}
		}
		if found == nil {
			return Lease{}, errors.New("incomplete recovery snapshot")
		}
		resolved = append(resolved, pool.Resolved{Repository: repo, RequestedRef: found.HeadRef, OID: found.HeadOID})
	}
	generation, err := m.store.WorkspaceGeneration(ctx, string(w.ID))
	if err != nil {
		return Lease{}, err
	}
	if lease, err := m.tryRetainedResume(ctx, old, w, generation, snaps, agent, pid, opts); err != nil || lease.Ready {
		return lease, err
	}
	lease, err := m.allocate(ctx, w, resolved, generation, agent, pid, opts.Lease, "RESTORING", oldID, opts.AgentSessionID)
	if err != nil {
		return Lease{}, err
	}
	return lease, nil
}

// lockWorkspaceRecovery は復元予約と復元資産の破棄を調停する。slot 排他が必要な経路はこの排他を先に取る。
func (m *Manager) lockWorkspaceRecovery(ctx context.Context, workspaceID string) (context.Context, func(), error) {
	return m.slotLocks.Acquire(ctx, "workspace-recovery\x00"+workspaceID)
}

// waitForSnapshot は session の保存完了を待つ。
// readiness timeout は状態の変化を待つ時間だけを区切り、状態の読み取りには掛けない。
// 読み取りにも掛けると、隔離や期限切れという終端の理由が deadline exceeded に化ける。
func (m *Manager) waitForSnapshot(ctx context.Context, sessionID string) (state.Session, []state.Snapshot, error) {
	waitCtx, cancel := context.WithTimeout(ctx, m.Config().MaxReadinessTimeout())
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		session, err := m.store.SessionByID(ctx, sessionID)
		if err != nil {
			return state.Session{}, nil, err
		}
		snapshots, err := m.store.Snapshots(ctx, sessionID)
		if err != nil {
			return state.Session{}, nil, err
		}
		if session.State == "ARCHIVED" {
			w, workspaceErr := m.store.SessionWorkspace(ctx, sessionID)
			if workspaceErr != nil {
				return session, snapshots, workspaceErr
			}
			usable, usableErr := m.recoveryUsable(ctx, sessionID, w, snapshots, time.Now())
			if usableErr != nil {
				return session, snapshots, usableErr
			}
			if usable {
				return session, snapshots, nil
			}
		}
		if session.State == "EXPIRED" {
			return session, snapshots, errors.New("session recovery snapshot expired while waiting for archive")
		}
		slot, err := m.store.Slot(ctx, session.SlotID)
		if err == nil && (slot.State == "FAILED" || slot.State == "QUARANTINED") {
			return session, snapshots, fmt.Errorf("session archive failed: slot is %s", slot.State)
		}
		select {
		case <-waitCtx.Done():
			return session, snapshots, waitCtx.Err()
		case <-ticker.C:
		}
	}
}
