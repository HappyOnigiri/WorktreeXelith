package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/config"
	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/gitx"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

func TestRepositoryRestoresRespectInteractiveSlotsAndStopAfterFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m := &Manager{cfg: config.Defaults()}
	parent := &jobSlot{queue: newJobQueue(2), class: jobClassInteractive}
	if !parent.Acquire(ctx) {
		t.Fatal(ctx.Err())
	}
	defer parent.Release()
	entered, release := make(chan int, 4), make(chan struct{})
	failed, finish := make(chan struct{}), make(chan struct{})
	wantErr := errors.New("repository failed")
	result := make(chan error, 1)
	go func() {
		result <- m.runRepositoryRestores(gitx.WithLockWaiter(ctx, parent), discovery.Workspace{}, 4, func(_ context.Context, i int) error {
			entered <- i
			if i == 0 {
				<-release
				close(failed)
				return wantErr
			}
			<-finish
			return nil
		})
	}()
	var started []int
	for range 2 {
		select {
		case i := <-entered:
			started = append(started, i)
		case <-ctx.Done():
			t.Fatal("two repository workers did not overlap")
		}
	}
	if started[0]+started[1] != 1 {
		t.Fatalf("unexpected initial tasks %v", started)
	}
	if _, count := parent.queue.counts(jobClassInteractive); count != 2 {
		t.Fatalf("active interactive permits=%d, want 2", count)
	}
	close(release)
	<-failed
	waitUntil(t, time.Second, func() bool {
		_, running := parent.queue.counts(jobClassInteractive)
		return running == 1
	})
	select {
	case err := <-result:
		t.Fatalf("parent returned %v before the other worker finished", err)
	default:
	}
	close(finish)
	if err := <-result; !errors.Is(err, wantErr) {
		t.Fatalf("restore error = %v, want %v", err, wantErr)
	}
	if len(entered) != 0 {
		t.Fatalf("started %d more tasks after the first error", len(entered))
	}
}

func TestRepositoryRestoresRunInOrderWithOnePermitOrSerialConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		limit    int
		parallel bool
	}{{"one permit", 1, true}, {"serial config", 2, false}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.WorkspaceDefaults.Resume.ParallelRepositories = &tc.parallel
			m := &Manager{cfg: cfg}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			parent := &jobSlot{queue: newJobQueue(tc.limit), class: jobClassInteractive}
			if !parent.Acquire(ctx) {
				t.Fatal(ctx.Err())
			}
			defer parent.Release()
			var mu sync.Mutex
			var got []int
			err := m.runRepositoryRestores(gitx.WithLockWaiter(ctx, parent), discovery.Workspace{}, 3, func(ctx context.Context, i int) error {
				if gitx.LockWaiterFrom(ctx) != parent {
					return errors.New("serial restore relinquished its permit")
				}
				mu.Lock()
				defer mu.Unlock()
				got = append(got, i)
				return nil
			})
			if err != nil || !reflect.DeepEqual(got, []int{0, 1, 2}) {
				t.Fatalf("restore order=%v, error=%v", got, err)
			}
		})
	}
}

func TestParallelRestoreFailureLeavesSlotUnavailable(t *testing.T) {
	t.Parallel()
	requireDaemonIntegration(t)
	f := runningManagerFixture(t, func(s *managerFixtureSetup) {
		s.Config.Pool.WarmPerWorkspace = 0
		s.Config.Pool.PreparationConcurrency = 2
		s.Config.Workspaces[filepath.Join(s.Root, "bundle")] = config.Workspace{
			Repositories: map[string]config.Repository{
				"broken": {Prepare: config.Prepare{
					Command: []string{"/bin/sh", "-c", `test ! -e "$1"`, "wx-test", filepath.Join(s.Root, "fail-restore")},
				}},
			},
		}
	})
	ctx := context.Background()
	bundle := filepath.Join(f.Root, "bundle")
	initGitRepo(t, filepath.Join(bundle, "broken"))
	initGitRepo(t, filepath.Join(bundle, "healthy"))
	original := leaseResumeFixture(t, f, bundle)
	archiveResumeFixture(t, f, original)
	writeResumeFile(t, f.Root, "fail-restore", "")
	restoring, err := f.Manager.Resume(ctx, original.SessionID, "claude", os.Getpid(), false)
	if err != nil || restoring.Ready || restoring.Path == original.Path {
		t.Fatalf("prepare command should force full restore: %+v, %v", restoring, err)
	}
	err = waitReady(ctx, f.Manager, 30*time.Second, restoring.SessionID, restoring.Token)
	if err == nil || !strings.Contains(err.Error(), "readiness failed") {
		t.Fatalf("restore with a failing repository reached ready: %v", err)
	}
	slot, err := f.Store.Slot(ctx, restoring.SessionID)
	if err != nil || slot.State != "QUARANTINED" {
		t.Fatalf("partial restore slot: %+v, %v", slot, err)
	}
	parent, err := f.Store.Slot(ctx, original.SessionID)
	if err != nil || parent.State != "SNAPSHOTTED" || parent.FailureCode == state.RetainedWorktreeChanged {
		t.Fatalf("failed restore affected parent: %+v, %v", parent, err)
	}
}
