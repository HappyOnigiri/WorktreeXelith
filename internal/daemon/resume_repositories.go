package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/HappyOnigiri/WorktreeX/internal/archive"
	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/gitx"
	"github.com/HappyOnigiri/WorktreeX/internal/pool"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
	"github.com/HappyOnigiri/WorktreeX/internal/workspace"
)

func (m *Manager) restoreRepository(ctx context.Context, archiveManager *archive.Manager, id string, w discovery.Workspace, r pool.Resolved, repository state.SlotRepository, snapshot state.Snapshot) error {
	stored, err := m.store.SlotRepository(ctx, id, string(r.Repository.ID))
	if err != nil {
		return err
	}
	if stored.State == "READY" {
		if err := archiveManager.Preparer.ValidateRestoringSlotWorktreeOwnership(ctx, r.Repository, stored.WorktreePath, r.OID, id); err != nil {
			return restoreRepositoryFailure{err: err, ownership: true}
		}
		return nil
	}
	if stored.State == "RESTORE_RUNNING" {
		if override := m.Config().RepositoryFor(string(w.Root), r.Repository.RelativePath, string(r.Repository.MainPath)); len(override.Prepare.Command) > 0 {
			err := errors.New("restore preparation command completion is ambiguous after interruption")
			return restoreRepositoryFailure{err: err, code: "RESTORE_AMBIGUOUS"}
		}
	} else if err := m.store.SetSlotRepositoryState(ctx, id, string(r.Repository.ID), []string{"RESTORING"}, "RESTORE_RUNNING"); err != nil {
		return err
	}
	repositoryPath := repository.WorktreePath

	// 子の snapshot は archive が state を持たない形を保つため、ここで読んで値として渡す。
	submodules, submodulesErr := m.store.SubmoduleSnapshots(ctx, snapshot.SessionID, string(r.Repository.ID))
	if submodulesErr != nil {
		return submodulesErr
	}
	if err := archiveManager.Restore(ctx, r.Repository, repositoryPath, id, snapshot, submodules); err != nil {
		return restoreRepositoryFailure{err: err, code: "RESTORE_FAILED"}
	}
	identity, identityErr := archiveManager.Preparer.WorktreeIdentity(repositoryPath)
	if identityErr != nil {
		return restoreRepositoryFailure{err: fmt.Errorf("%w: capture restored worktree identity: %w", state.ErrOwnership, identityErr), ownership: true}
	}
	if err := m.store.RecordSlotRepositoryIdentity(ctx, id, string(r.Repository.ID), identity); err != nil {
		return err
	}
	if err := m.store.SetSlotRepositoryState(ctx, id, string(r.Repository.ID), []string{"RESTORE_RUNNING"}, "READY"); err != nil {
		return err
	}
	return nil
}

type restoreRepositoryFailure struct {
	err       error
	code      string
	ownership bool
}

func (f restoreRepositoryFailure) Error() string { return f.err.Error() }
func (f restoreRepositoryFailure) Unwrap() error { return f.err }

func (m *Manager) recordRepositoryRestoreFailure(ctx context.Context, id string, err error) {
	var failure restoreRepositoryFailure
	if ctx.Err() != nil || !errors.As(err, &failure) {
		return
	}
	if failure.ownership {
		m.quarantineOwnershipFailure(id, []string{"RESTORING"}, err)
		return
	}
	code, detail := failure.code, ""
	var prepareErr *workspace.PrepareCommandError
	if errors.As(err, &prepareErr) {
		detail = prepareErr.DetailPath
		if prepareErr.FailureID != "" {
			code += ":" + prepareErr.FailureID
		}
	} else if gitCode, gitDetail, ok := gitFailureInfo("RESTORE", err, m.prepareDetailDir); ok {
		code, detail = gitCode, gitDetail
	}
	m.log.Error("restore failed", "slot_id", id, "error", err)
	_ = m.store.SetSlotStateWithDetail(ctx, id, []string{"RESTORING"}, "QUARANTINED", code, detail)
}

func (m *Manager) runRepositoryRestores(ctx context.Context, w discovery.Workspace, count int, restore func(context.Context, int) error) error {
	parent, _ := gitx.LockWaiterFrom(ctx).(*jobSlot)
	parallel := m.Config().WorkspaceFor(string(w.Root)).Resume.ParallelRepositories
	if count < 2 || parent == nil || parent.queue.limit(jobClassInteractive) < 2 || parallel != nil && !*parallel {
		for i := range count {
			if err := restore(ctx, i); err != nil {
				return err
			}
		}
		return nil
	}

	parent.Release()
	pending, stop := context.WithCancel(ctx)
	defer stop()
	var workers sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	next := 0
	for range 2 {
		workers.Go(func() {
			permit := &jobSlot{queue: parent.queue, class: jobClassInteractive}
			workerCtx := gitx.WithLockWaiter(ctx, permit)
			defer permit.Release()
			for pending.Err() == nil && permit.Acquire(pending) {
				mu.Lock()
				if pending.Err() != nil || next == count {
					mu.Unlock()
					return
				}
				i := next
				next++
				mu.Unlock()
				if err := restore(workerCtx, i); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
						stop()
					}
					mu.Unlock()
					return
				}
			}
		})
	}
	workers.Wait()
	if firstErr != nil {
		return firstErr
	}
	if !parent.Acquire(ctx) {
		return ctx.Err()
	}
	return ctx.Err()
}
