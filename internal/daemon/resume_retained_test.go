package daemon

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

func TestResumeReleasesRetainedWorktreeToNewSession(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	f := retainedResumeFixture(t)
	m, ctx := f.Manager, context.Background()
	repo := filepath.Join(f.Root, "repo")
	initGitRepo(t, repo)
	gitRun(t, repo, "config", "core.excludesFile", filepath.Join(f.Root, "exclude"))
	writeResumeFile(t, f.Root, "exclude", "local.cfg\n")
	original := leaseResumeFixture(t, f, repo)
	writeResumeFile(t, original.Path, "committed", "in-session commit\n")
	gitRun(t, original.Path, "add", "committed")
	gitRun(t, original.Path, "commit", "-m", "in-session commit")
	head := gitOutput(t, original.Path, "rev-parse", "HEAD")
	writeResumeFile(t, original.Path, "tracked.txt", "staged\n")
	gitRun(t, original.Path, "add", "tracked.txt")
	writeResumeFile(t, original.Path, "tracked.txt", "working\n")
	writeResumeFile(t, original.Path, "untracked", "untracked\n")
	writeResumeFile(t, original.Path, "local.cfg", "ignored\n")
	if err := m.BindAgentSession(ctx, original.SessionID, original.Token, "retained-native"); err != nil {
		t.Fatal(err)
	}
	archiveResumeFixture(t, f, original)

	start := make(chan struct{})
	results := make(chan Lease, 2)
	errs := make(chan error, 2)
	var calls sync.WaitGroup
	for range 2 {
		calls.Go(func() {
			<-start
			lease, err := m.Resume(ctx, original.SessionID, "claude", os.Getpid(), false)
			if err != nil {
				errs <- err
				return
			}
			results <- lease
		})
	}
	close(start)
	calls.Wait()
	close(results)
	close(errs)
	if len(results) != 1 || !errors.Is(<-errs, state.ErrResumeInProgress) {
		t.Fatalf("concurrent resume succeeded %d times, want one success and one in-progress error", len(results))
	}
	child := <-results
	if !child.Ready || child.Path != original.Path || child.SessionID == original.SessionID || child.Token == original.Token {
		t.Fatalf("unexpected retained lease: session=%s ready=%t path=%s", child.SessionID, child.Ready, child.Path)
	}
	record, err := f.Store.SessionByID(ctx, child.SessionID)
	if err != nil || record.SlotID != original.SessionID || record.ParentSessionID != original.SessionID || record.AgentSessionID != "retained-native" {
		t.Fatalf("retained child: %+v, %v", record, err)
	}
	if err := m.WaitReady(ctx, child.SessionID, child.Token); err != nil {
		t.Fatal(err)
	}
	if p, err := m.LeaseProgress(ctx, child.SessionID, child.Token); err != nil || p.State != "LEASED" {
		t.Fatalf("retained readiness: %+v, %v", p, err)
	}
	if _, err := m.LeaseProgress(ctx, original.SessionID, original.Token); err == nil {
		t.Fatal("old owner could read the new lease's readiness")
	}
	if err := m.Release(ctx, original.SessionID, original.Token, "stale"); err != nil {
		t.Fatal(err)
	}
	if got := gitOutput(t, child.Path, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD after retained resume=%s, want %s", got, head)
	}
	if got := gitOutput(t, child.Path, "status", "--porcelain", "--ignored"); !strings.Contains(got, "MM tracked.txt") ||
		!strings.Contains(got, "?? untracked") || !strings.Contains(got, "!! local.cfg") {
		t.Fatalf("worktree status after retained lease:\n%s", got)
	}

	archiveResumeFixture(t, f, child)
	if _, changed, err := f.Store.ScheduleRemoval(ctx, record.SlotID, original.SessionID); err != nil || changed {
		t.Fatalf("stale GC candidate: changed=%t, err=%v", changed, err)
	}
	historical, err := m.Resume(ctx, original.SessionID, "claude", os.Getpid(), false)
	if err != nil || historical.Ready || historical.Path == child.Path {
		t.Fatalf("historical resume should allocate a new slot: %+v, %v", historical, err)
	}
	latest, err := m.Resume(ctx, child.SessionID, "claude", os.Getpid(), false)
	if err != nil || !latest.Ready || latest.Path != child.Path {
		t.Fatalf("latest resume should reuse the slot: %+v, %v", latest, err)
	}
	archiveResumeFixture(t, f, latest)
}

func TestResumeProtectsChangedRetainedWorktreeFromRemoval(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	f := retainedResumeFixture(t)
	ctx := context.Background()
	repo := filepath.Join(f.Root, "repo")
	initGitRepo(t, repo)
	old := leaseResumeFixture(t, f, repo)
	archiveResumeFixture(t, f, old)
	writeResumeFile(t, old.Path, "tracked.txt", "changed after snapshot\n")
	lease, err := f.Manager.Resume(ctx, old.SessionID, "claude", os.Getpid(), false)
	if err != nil || lease.Ready || lease.Path == old.Path {
		t.Fatalf("wanted fallback from changed worktree: %+v, %v", lease, err)
	}
	slot, err := f.Store.Slot(ctx, old.SessionID)
	if err != nil || slot.State != "SNAPSHOTTED" || slot.FailureCode != state.RetainedWorktreeChanged || slot.FailureDetailPath != old.Path {
		t.Fatalf("retained worktree protection: %+v, %v", slot, err)
	}
	if _, changed, err := f.Manager.reserveRemoval(ctx, slot.ID, old.SessionID, false); err != nil || changed {
		t.Fatalf("protected slot scheduled for removal: changed=%t, err=%v", changed, err)
	}
	if content, err := os.ReadFile(filepath.Join(old.Path, "tracked.txt")); err != nil || string(content) != "changed after snapshot\n" {
		t.Fatalf("protected worktree contents = %q, %v", content, err)
	}
}

func TestRetainedResumeAfterDaemonRestart(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	f := retainedResumeFixture(t)
	repo := filepath.Join(f.Root, "repo")
	initGitRepo(t, repo)
	original := leaseResumeFixture(t, f, repo)
	archiveResumeFixture(t, f, original)

	f.Manager.Close()
	f.Manager = newManager(f.Config, f.Store, slog.New(slog.NewTextHandler(f.logs, nil)))
	f.Manager.start()
	ctx := context.Background()
	next, err := f.Manager.Resume(ctx, original.SessionID, "claude", os.Getpid(), false)
	if err != nil || !next.Ready || next.Path != original.Path {
		t.Fatalf("resume after restart: %+v, %v", next, err)
	}
	archiveResumeFixture(t, f, next)
}

func TestCleanReservationWinsWhileRetainedResumeIsValidating(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	f := retainedResumeFixture(t)
	m := f.Manager
	repo := filepath.Join(f.Root, "repo")
	initGitRepo(t, repo)
	old := leaseResumeFixture(t, f, repo)
	archiveResumeFixture(t, f, old)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	blocked, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	m.git.SetBeforeRunAtHook(func([]string) {
		once.Do(func() {
			close(blocked)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		})
	})
	outcome := make(chan error, 1)
	go func() {
		_, err := m.Resume(ctx, old.SessionID, "claude", os.Getpid(), false)
		outcome <- err
	}()
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal("retained validation did not reach Git")
	}
	if _, err := m.Clean(ctx, CleanRequest{Path: repo}); err != nil {
		t.Fatal(err)
	}
	close(proceed)
	if err := <-outcome; !errors.Is(err, state.ErrCleanInProgress) {
		t.Fatalf("resume while a clean is reserved: %v", err)
	}
	waitUntil(t, 15*time.Second, func() bool {
		slot, err := f.Store.Slot(ctx, old.SessionID)
		return err == nil && slot.State == "ARCHIVED"
	})
}

func TestForgetProtectsLeasedRetainedWorktreeAndDiscardsArchivedHistory(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	f := retainedResumeFixture(t)
	repo := filepath.Join(f.Root, "repo")
	initGitRepo(t, repo)
	old := leaseResumeFixture(t, f, repo)
	archiveResumeFixture(t, f, old)
	ctx := context.Background()
	next, err := f.Manager.Resume(ctx, old.SessionID, "claude", os.Getpid(), false)
	if err != nil || !next.Ready {
		t.Fatalf("resume retained lease: %+v, %v", next, err)
	}
	if _, err := f.Manager.Forget(ctx, repo, true); !errors.Is(err, state.ErrWorkspaceInUse) {
		t.Fatalf("forget with an active retained lease: %v", err)
	}
	if refs := gitOutput(t, repo, "for-each-ref", "refs/wx/recovery"); refs == "" {
		t.Fatal("forget removed the parent recovery refs while the slot was leased")
	}
	archiveResumeFixture(t, f, next)
	waitUntil(t, 10*time.Second, func() bool {
		diagnostics, err := f.Store.StatusDiagnostics(ctx)
		return err == nil && diagnostics.Jobs.Pending == 0 && diagnostics.Jobs.Running == 0
	})
	workspace, err := f.Store.WorkspaceByRoot(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := f.Store.CreateJob(ctx, "ENSURE_STANDBY", string(workspace.ID), "", "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.Manager.Forget(ctx, repo, true)
	if err != nil || result.DiscardedSessions != 2 || result.ReclaimedSlots != 1 {
		t.Fatalf("forget with only retained history: %+v, %v", result, err)
	}
	if _, err := f.Store.JobByID(ctx, pending.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("pending standby job after forget: %v, want it deleted", err)
	}
	if refs := gitOutput(t, repo, "for-each-ref", "refs/wx/recovery"); refs != "" {
		t.Fatalf("recovery refs remained after forget: %s", refs)
	}
}

func retainedResumeFixture(t *testing.T) *managerFixture {
	t.Helper()
	return runningManagerFixture(t, func(s *managerFixtureSetup) {
		s.Config.Pool.WarmPerWorkspace = 0
		s.Config.Retention.EndedWorktree.Duration = time.Hour
		s.Config.Discovery.ReconcileInterval.Duration = time.Hour
	})
}

func leaseResumeFixture(t *testing.T, f *managerFixture, repo string) Lease {
	t.Helper()
	ctx := context.Background()
	lease, err := f.Manager.ResolveAndLease(ctx, repo, nil, "claude", os.Getpid(), leaseAttrs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := waitReady(ctx, f.Manager, 30*time.Second, lease.SessionID, lease.Token); err != nil {
		t.Fatal(err)
	}
	return lease
}

func archiveResumeFixture(t *testing.T, f *managerFixture, lease Lease) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.Manager.Release(ctx, lease.SessionID, lease.Token, "test"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Manager.waitForSnapshot(ctx, lease.SessionID); err != nil {
		t.Fatal(err)
	}
}

func writeResumeFile(t *testing.T, path, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(path, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
