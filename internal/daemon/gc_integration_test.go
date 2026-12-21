package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/pool"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

func TestGCExpiresSnapshotRefsOnlyAfterArchivingWorktree(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	f := runningManagerFixture(t, func(s *managerFixtureSetup) {
		s.Config.Pool.WarmPerWorkspace = 0
		s.Config.Retention.EndedWorktree.Duration = 0
		s.Config.Retention.RecoverySnapshot.Duration = -time.Hour
		s.Config.Discovery.ReconcileInterval.Duration = time.Hour
	})
	store, m := f.Store, f.Manager
	repo := filepath.Join(f.Root, "repo")
	initGitRepo(t, repo)
	ctx := context.Background()
	lease, err := m.ResolveAndLease(ctx, repo, nil, "codex", os.Getpid(), leaseAttrs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := waitReady(ctx, m, 10*time.Second, lease.SessionID, lease.Token); err != nil {
		t.Fatal(err)
	}
	if err := m.Release(ctx, lease.SessionID, lease.Token, "test"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		session, _ := store.SessionByID(ctx, lease.SessionID)
		return session.State == "ARCHIVED"
	})
	snapshots, err := store.Snapshots(ctx, lease.SessionID)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("snapshots=%+v err=%v", snapshots, err)
	}
	if _, err := m.GC(ctx, false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		slot, _ := store.Slot(ctx, lease.SessionID)
		_, pathErr := os.Stat(lease.Path)
		return slot.State == "ARCHIVED" && os.IsNotExist(pathErr)
	})
	if _, err := m.GC(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lease.Path); !os.IsNotExist(err) {
		t.Fatalf("ended worktree still exists: %v", err)
	}
	session, err := store.SessionByID(ctx, lease.SessionID)
	if err != nil || session.State != "EXPIRED" {
		t.Fatalf("expired session=%+v err=%v", session, err)
	}
	if remaining, err := store.Snapshots(ctx, lease.SessionID); err != nil || len(remaining) != 0 {
		t.Fatalf("remaining snapshots=%+v err=%v", remaining, err)
	}
	for _, ref := range []string{snapshots[0].HeadRef, snapshots[0].WorktreeRef} {
		cmd := exec.Command("git", "show-ref", "--verify", ref)
		cmd.Dir = repo
		if err := cmd.Run(); err == nil {
			t.Fatalf("expired recovery ref still exists: %s", ref)
		}
	}
}

// 隔離 slot は retention を過ぎたら GC が通常の REMOVE で消す。
// 所有権を証明できないうちは実体を残して QUARANTINED へ戻し、証明が通る次の周回で片付く。
func TestGCRemovesRegisteredQuarantineWithoutCachedIdentity(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	f := manualManagerFixture(t, func(s *managerFixtureSetup) {
		s.Config.Pool.WarmPerWorkspace = 0
		s.Config.Retention.Quarantined.Duration = 0
	})
	cfg, store, m := f.Config, f.Store, f.Manager
	runner := m.git
	runner.SetTimeout(10 * time.Second)
	repoPath := filepath.Join(f.Root, "repo")
	initGitRepo(t, repoPath)
	ctx := context.Background()
	discoverer := discovery.Discoverer{Git: runner, Config: cfg}
	w, err := discoverer.Resolve(ctx, repoPath)
	if err != nil {
		t.Fatal(err)
	}
	w = registerTestWorkspace(t, store, w)
	resolved, err := pool.ResolveBranches(ctx, runner, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := domain.NewID()
	slotRelative, err := slotRelPath(string(w.ID), id)
	if err != nil {
		t.Fatal(err)
	}
	slotRoot := filepath.Join(cfg.Storage.WorktreeRoot, slotRelative)
	if err := os.MkdirAll(slotRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	repos := []state.SlotRepository{{RepositoryID: string(w.Repositories[0].ID), DirName: testDirName(w.Repositories[0], cfg), State: "PREPARING", RequestedRef: resolved[0].RequestedRef, BaseOID: resolved[0].OID, Fingerprint: "test"}}
	slot := storeSlotAt(t, store, cfg.Storage.WorktreeRoot, string(w.ID), id, slotRoot, 1, "PREPARING")
	prepareJob, err := store.CreateStandby(ctx, slot, repos)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.prepareSlot(ctx, id, w, resolved, repos); err != nil {
		t.Fatal(err)
	}
	claimedPrepare, err := store.ClaimJob(ctx, prepareJob.ID, "setup")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishJob(ctx, claimedPrepare.ID, "setup", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSlotState(ctx, id, []string{"READY"}, "QUARANTINED", "WORKTREE_OWNERSHIP_UNCERTAIN"); err != nil {
		t.Fatal(err)
	}
	candidates, err := store.QuarantinedGCCandidates(ctx, state.FormatTime(time.Now().UTC()))
	if err != nil || len(candidates) != 1 || candidates[0].SlotID != id {
		t.Fatalf("quarantined candidates=%+v err=%v", candidates, err)
	}

	// manager の古い identity cache に依存せず、DB 登録済みの隔離実体を回収する。
	if _, changed, err := store.ScheduleQuarantinedRemoval(ctx, id); err != nil || !changed {
		t.Fatalf("schedule changed=%v err=%v", changed, err)
	}
	m.mu.Lock()
	m.roots, m.rootIdentities = map[string]bool{}, nil
	m.mu.Unlock()
	recovered, err := store.RecoverJobs(ctx, true)
	if err != nil || len(recovered) != 1 {
		t.Fatalf("removal jobs=%+v err=%v", recovered, err)
	}
	if err := m.runRecoveredJob(ctx, recovered[0]); err != nil {
		t.Fatal(err)
	}
	if stored, err := store.Slot(ctx, id); err != nil || stored.State != "ARCHIVED" {
		t.Fatalf("slot after removal=%+v err=%v", stored, err)
	}
	if _, err := os.Stat(slotRoot); !os.IsNotExist(err) {
		t.Fatalf("quarantined worktree still exists: %v", err)
	}
}

// recovery ref の欠損で隔離した slot は、owner session を持ったまま保持期限後の GC で消える。
// session と snapshot の記録は残り、利用者が選んだ破棄コマンドで workspace を解除できる。
func TestGCReclaimsMissingRecoveryRefSlotAndKeepsDiscardCommandsWorking(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	for name, discard := range map[string]func(ctx context.Context, f forgetFixture) error{
		"discard-recovery then forget": func(ctx context.Context, f forgetFixture) error {
			result, err := f.manager.DiscardRecovery(ctx, f.repository, false)
			if err != nil {
				return err
			}
			if result.Discarded != 1 || result.Targets[0].SlotState != "ARCHIVED" {
				return fmt.Errorf("discard result=%+v", result)
			}
			_, err = f.manager.Forget(ctx, f.repository, false)
			return err
		},
		"forget --discard-recovery": func(ctx context.Context, f forgetFixture) error {
			_, err := f.manager.Forget(ctx, f.repository, true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newForgetFixture(t)
			ctx := context.Background()
			slot := f.quarantineMissingRef(ctx, t)

			// 期限内は残す。
			if _, err := f.manager.GC(ctx, false); err != nil {
				t.Fatal(err)
			}
			if kept, err := f.store.Slot(ctx, slot.ID); err != nil || kept.State != "QUARANTINED" {
				t.Fatalf("slot inside the retention window=%+v err=%v", kept, err)
			}
			if _, err := os.Stat(slot.Path); err != nil {
				t.Fatalf("worktree inside the retention window: %v", err)
			}

			f.expireQuarantine(ctx, t, slot.ID)
			if _, err := f.manager.GC(ctx, false); err != nil {
				t.Fatal(err)
			}
			f.runRemoval(ctx, t, slot.ID)
			if removed, err := f.store.Slot(ctx, slot.ID); err != nil || removed.State != "ARCHIVED" {
				t.Fatalf("slot after the retention window=%+v err=%v", removed, err)
			}
			if _, err := os.Stat(slot.Path); !os.IsNotExist(err) {
				t.Fatalf("quarantined worktree still exists: %v", err)
			}
			if session, err := f.store.SessionByID(ctx, "session"); err != nil || session.State != "QUARANTINED" {
				t.Fatalf("session after the removal=%+v err=%v", session, err)
			}
			if err := discard(ctx, f); err != nil {
				t.Fatalf("%s after the removal: %v", name, err)
			}
			if _, err := f.store.WorkspaceByRoot(ctx, f.repository); err == nil {
				t.Fatal("workspace is still registered after forget")
			}
		})
	}
}

// 保持期限を過ぎても、復元が進行中か agent が動いている隔離 slot は残す。
func TestGCKeepsExpiredQuarantineInUse(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	ctx := context.Background()
	for name, use := range map[string]func(t *testing.T, f forgetFixture){
		"restore": func(t *testing.T, f forgetFixture) {
			child := testSlot(t, f.manager, string(f.workspace.ID), "child", 1, "RESTORING")
			session := state.Session{ID: "child", WorkspaceID: child.WorkspaceID, SlotID: child.ID, State: "RESTORING", AgentKind: "codex", TokenHash: state.HashToken("child"), ParentSessionID: "session"}
			job, err := f.store.CreateSlotSession(ctx, child, nil, session, "RESTORE")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.ClaimJob(ctx, job.ID, "worker"); err != nil {
				t.Fatal(err)
			}
		},
		"agent": func(t *testing.T, f forgetFixture) {
			if _, err := f.raw.ExecContext(ctx, `UPDATE sessions SET agent_pid=?,released_at=? WHERE id='session'`, os.Getpid(), state.FormatTime(time.Now())); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newForgetFixture(t)
			slot := f.quarantineMissingRef(ctx, t)
			use(t, f)
			f.expireQuarantine(ctx, t, slot.ID)
			if _, err := f.manager.GC(ctx, false); err != nil {
				t.Fatal(err)
			}
			if kept, err := f.store.Slot(ctx, slot.ID); err != nil || kept.State != "QUARANTINED" {
				t.Fatalf("slot in use=%+v err=%v", kept, err)
			}
			if _, err := os.Stat(slot.Path); err != nil {
				t.Fatalf("worktree in use: %v", err)
			}
		})
	}
}

// quarantineMissingRef は保存済みの返却から recovery ref を失わせ、owner の残る隔離 slot を作る。
func (f forgetFixture) quarantineMissingRef(ctx context.Context, t *testing.T) state.Slot {
	t.Helper()
	recovery := f.seedRecovery(ctx, t)
	gitRun(t, f.repository, "update-ref", "-d", "refs/wx/recovery/head")
	if err := f.store.QuarantineMissingRecoveryRef(ctx, "refs/wx/recovery/head"); err != nil {
		t.Fatal(err)
	}
	slot, err := f.store.Slot(ctx, recovery.slot.ID)
	if err != nil || slot.State != "QUARANTINED" || slot.OwnerSessionID != "session" {
		t.Fatalf("quarantined slot=%+v err=%v", slot, err)
	}
	return slot
}

func (f forgetFixture) expireQuarantine(ctx context.Context, t *testing.T, slotID string) {
	t.Helper()
	at := time.Now().Add(-f.manager.Config().System.Retention.Quarantined.Duration - time.Minute)
	if _, err := f.raw.ExecContext(ctx, `UPDATE slots SET updated_at=? WHERE id=?`, state.FormatTime(at), slotID); err != nil {
		t.Fatal(err)
	}
}

// runRemoval は GC が予約した REMOVE job を、worker の代わりに実行して完了させる。
func (f forgetFixture) runRemoval(ctx context.Context, t *testing.T, slotID string) {
	t.Helper()
	jobs, err := f.store.RecoverJobs(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		if job.Kind != "REMOVE" || job.SlotID != slotID {
			continue
		}
		claimed, err := f.store.ClaimJob(ctx, job.ID, "test")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.manager.runRecoveredJob(ctx, claimed); err != nil {
			t.Fatal(err)
		}
		if err := f.store.FinishJob(ctx, claimed.ID, "test", nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("GC did not schedule a removal for %s: jobs=%+v", slotID, jobs)
}
