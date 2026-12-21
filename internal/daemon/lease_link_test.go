package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/rpc"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

// leaseWithLink は wx new --link と同じ順で、貸出・準備待ち・symlink の作成・確認を行う。
func leaseWithLink(t *testing.T, f *managerFixture, repo, link string, owner Lease) Lease {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(rpc.ResolveAndLeaseParams{
		Agent: "wx-path", CWD: repo, LeaseKind: state.LeaseKindPath, LeaseLinkPath: link,
		LeaseOwnerSessionID: owner.SessionID, LeaseOwnerToken: owner.Token,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := Handler{Manager: f.Manager}
	result, err := handler.dispatch(ctx, "ResolveAndLease", raw)
	if err != nil {
		t.Fatal(err)
	}
	lease, ok := result.(Lease)
	if !ok {
		t.Fatalf("ResolveAndLease result type=%T", result)
	}
	if err := waitReady(ctx, f.Manager, 10*time.Second, lease.SessionID, lease.Token); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(lease.Path, link); err != nil {
		t.Fatal(err)
	}
	if err := confirmLeaseLink(f, lease); err != nil {
		t.Fatal(err)
	}
	return lease
}

func confirmLeaseLink(f *managerFixture, lease Lease) error {
	raw, err := json.Marshal(map[string]string{"session_id": lease.SessionID, "token": lease.Token})
	if err != nil {
		return err
	}
	_, err = Handler{Manager: f.Manager}.dispatch(context.Background(), "ConfirmLeaseLink", raw)
	return err
}

func waitArchived(t *testing.T, f *managerFixture, sessionID string) {
	t.Helper()
	waitUntil(t, 20*time.Second, func() bool {
		session, _ := f.Store.SessionByID(context.Background(), sessionID)
		return session.State == "ARCHIVED"
	})
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// 返却の経路によらず symlink だけが消え、貸出先に書いた作業は保存される。
func TestReturnedLeaseRemovesItsLinkAndSavesTheWork(t *testing.T) {
	t.Parallel()
	for name, release := range map[string]func(*testing.T, *managerFixture, Lease){
		"wx release": func(t *testing.T, f *managerFixture, lease Lease) {
			if _, err := f.Manager.ReleaseLease(context.Background(), lease.SessionID, "wx-release", false); err != nil {
				t.Fatal(err)
			}
		},
		"expiry": func(t *testing.T, f *managerFixture, lease Lease) {
			setLeaseExpiry(t, f.DatabasePath, lease.SessionID, state.FormatTime(time.Now().Add(-time.Minute)))
			f.Manager.reconcileExpiredLeases(context.Background())
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, repo := leaseWorktreeFixture(t)
			link := filepath.Join(f.Root, "original path")
			lease := leaseWithLink(t, f, repo, link, Lease{})
			if err := os.WriteFile(filepath.Join(link, "work.txt"), []byte("work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// 使用中は周期処理が symlink に触れない。
			f.Manager.reconcileExpiredLeases(context.Background())
			if !pathExists(link) {
				t.Fatal("the link of an active lease was removed")
			}
			release(t, f, lease)
			if pathExists(link) {
				t.Fatal("the link outlived its lease")
			}
			waitArchived(t, f, lease.SessionID)
			if data, err := os.ReadFile(filepath.Join(lease.Path, "work.txt")); err != nil || string(data) != "work\n" {
				t.Fatalf("leased work=%q err=%v", data, err)
			}
			snapshots, err := f.Store.Snapshots(context.Background(), lease.SessionID)
			if err != nil || len(snapshots) != 1 {
				t.Fatalf("snapshots=%+v err=%v", snapshots, err)
			}
			if files := gitOutput(t, repo, "ls-tree", "-r", "--name-only", snapshots[0].WorktreeOID); !strings.Contains(files, "work.txt") {
				t.Fatalf("snapshot files=%q, want work.txt", files)
			}
			if session, err := f.Store.SessionByID(context.Background(), lease.SessionID); err != nil || session.LeaseLinkPath != "" {
				t.Fatalf("session=%+v err=%v, want the link record cleared", session, err)
			}
		})
	}
}

func TestDiscardedLeaseRemovesItsLink(t *testing.T) {
	t.Parallel()
	f, repo := leaseWorktreeFixture(t)
	link := filepath.Join(f.Root, "original")
	lease := leaseWithLink(t, f, repo, link, Lease{})
	if _, err := f.Manager.ReleaseLease(context.Background(), lease.SessionID, "wx-release", true); err != nil {
		t.Fatal(err)
	}
	if pathExists(link) {
		t.Fatal("the link outlived the discarded lease")
	}
}

// 親の worktree の中に作った symlink は、親の返却で snapshot より先に消える。
func TestOwnerReleaseRemovesChildLinksBeforeItsSnapshot(t *testing.T) {
	t.Parallel()
	f, repo := leaseWorktreeFixture(t)
	ctx := context.Background()
	owner, err := f.Manager.leaseWithPolicy(ctx, repo, nil, "codex", 0, false, leaseAttrs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := waitReady(ctx, f.Manager, 10*time.Second, owner.SessionID, owner.Token); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(owner.Path, "child")
	child := leaseWithLink(t, f, repo, link, owner)
	if err := os.WriteFile(filepath.Join(owner.Path, "owner.txt"), []byte("owner\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.Manager.Release(ctx, owner.SessionID, owner.Token, "test"); err != nil {
		t.Fatal(err)
	}
	if pathExists(link) {
		t.Fatal("the child link outlived its owner")
	}
	waitArchived(t, f, owner.SessionID)
	waitArchived(t, f, child.SessionID)
	snapshots, err := f.Store.Snapshots(ctx, owner.SessionID)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("snapshots=%+v err=%v", snapshots, err)
	}
	files := strings.Fields(gitOutput(t, repo, "ls-tree", "-r", "--name-only", snapshots[0].WorktreeOID))
	if joined := strings.Join(files, " "); !strings.Contains(joined, "owner.txt") || strings.Contains(joined, "child") {
		t.Fatalf("owner snapshot files=%q, want owner.txt without the child link", joined)
	}
	if err := confirmLeaseLink(f, child); err == nil {
		t.Fatal("a returned lease confirmed its link")
	}
}

// 返却の記録だけが済んで後始末の前に回収された SNAPSHOT ジョブも、symlink を消すまで保存しない。
func TestRecoveredSnapshotJobRemovesChildLinksFirst(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f, repo := leaseWorktreeFixture(t)
	ctx := context.Background()
	owner, err := f.Manager.leaseWithPolicy(ctx, repo, nil, "codex", 0, false, leaseAttrs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := waitReady(ctx, f.Manager, 10*time.Second, owner.SessionID, owner.Token); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(owner.Path, "locked")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "owner.txt"), []byte("owner\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "child")
	leaseWithLink(t, f, repo, link, owner)
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	session, err := f.Store.SessionByID(ctx, owner.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	// finishRelease を通さず、返却のコミット直後に daemon が止まった状態を作る。
	if _, changed, _, err := f.Store.ReleaseWithOutcome(ctx, session.ID, session.WorkspaceID, session.SlotID); err != nil || !changed {
		t.Fatalf("release changed=%v err=%v", changed, err)
	}
	if session, err = f.Store.SessionByID(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	var pending dependencyPendingError
	if err := f.Manager.snapshotSession(ctx, session); !errors.As(err, &pending) {
		t.Fatalf("snapshot err=%v, want it to wait for the link removal", err)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	f.Manager.recoverJobs(false)
	waitArchived(t, f, session.ID)
	if pathExists(link) {
		t.Fatal("the child link outlived the owner snapshot")
	}
	snapshots, err := f.Store.Snapshots(ctx, session.ID)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("snapshots=%+v err=%v", snapshots, err)
	}
	files := gitOutput(t, repo, "ls-tree", "-r", "--name-only", snapshots[0].WorktreeOID)
	if !strings.Contains(files, "locked/owner.txt") || strings.Contains(files, "child") {
		t.Fatalf("owner snapshot files=%q, want owner.txt without the child link", files)
	}
}

// 記録したパスが別のものに置き換わっていれば触らず、記録だけを消す。
func TestReturnedLeaseKeepsAReplacedPath(t *testing.T) {
	t.Parallel()
	f, repo := leaseWorktreeFixture(t)
	for name, replace := range map[string]func(string) error{
		"empty directory": func(path string) error { return os.Mkdir(path, 0o700) },
		"file":            func(path string) error { return os.WriteFile(path, []byte("mine"), 0o600) },
		"another link":    func(path string) error { return os.Symlink(repo, path) },
	} {
		link := filepath.Join(f.Root, strings.ReplaceAll(name, " ", "-"))
		lease := leaseWithLink(t, f, repo, link, Lease{})
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := replace(link); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Manager.ReleaseLease(context.Background(), lease.SessionID, "wx-release", false); err != nil {
			t.Fatal(err)
		}
		if !pathExists(link) {
			t.Fatalf("%s: the replaced path was removed", name)
		}
		if session, err := f.Store.SessionByID(context.Background(), lease.SessionID); err != nil || session.LeaseLinkPath != "" {
			t.Fatalf("%s: session=%+v err=%v, want the link record cleared", name, session, err)
		}
	}
}

// symlink を消せなくても返却は進み、周期処理が後で消す。
func TestLeaseLinkRemovalIsRetried(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f, repo := leaseWorktreeFixture(t)
	parent := filepath.Join(f.Root, "locked")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "original")
	lease := leaseWithLink(t, f, repo, link, Lease{})
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if _, err := f.Manager.ReleaseLease(context.Background(), lease.SessionID, "wx-release", false); err != nil {
		t.Fatal(err)
	}
	waitArchived(t, f, lease.SessionID)
	if !pathExists(link) || !strings.Contains(f.logs.tail(), "lease link removal failed") {
		t.Fatalf("link exists=%v logs=%q, want a logged failure", pathExists(link), f.logs.tail())
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	f.Manager.reconcileExpiredLeases(context.Background())
	if pathExists(link) {
		t.Fatal("the link was not removed by the next reconciliation")
	}
}

// symlink を消せないうちに workspace の登録が消えても、後の周期処理が消す。
func TestLeaseLinkRemovalSurvivesForget(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f, repo := leaseWorktreeFixture(t)
	ctx := context.Background()
	parent := filepath.Join(f.Root, "locked")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "original")
	lease := leaseWithLink(t, f, repo, link, Lease{})
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if _, err := f.Manager.ReleaseLease(ctx, lease.SessionID, "wx-release", true); err != nil {
		t.Fatal(err)
	}
	// 破棄した slot の削除が終わるまでは forget が断られる。
	waitUntil(t, 20*time.Second, func() bool { return f.Store.ForgetWorkspace(ctx, lease.SourceWorkspace) == nil })
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	f.Manager.reconcileExpiredLeases(ctx)
	if session, err := f.Store.SessionByID(ctx, lease.SessionID); pathExists(link) || err != nil || session.LeaseLinkPath != "" {
		t.Fatalf("link exists=%v session=%+v err=%v, want both cleared", pathExists(link), session, err)
	}
}

// agent が習慣で git worktree remove を実行しても、lock 済みの貸出先は消えない。
func TestGitWorktreeRemoveThroughALinkKeepsTheLease(t *testing.T) {
	t.Parallel()
	f, repo := leaseWorktreeFixture(t)
	link := filepath.Join(f.Root, "original")
	lease := leaseWithLink(t, f, repo, link, Lease{})
	command := exec.Command("git", "worktree", "remove", "--force", link)
	command.Dir = repo
	raw, err := command.CombinedOutput()
	output := string(raw)
	if err == nil {
		t.Fatalf("git worktree remove succeeded: %s", output)
	}
	if !strings.Contains(output, "locked") {
		t.Fatalf("git worktree remove output=%q, want a lock refusal", output)
	}
	if !pathExists(filepath.Join(lease.Path, ".git")) {
		t.Fatal("git worktree remove deleted the leased worktree")
	}
}

func TestWithLinkAcceptsOnlyCleanAbsolutePathsOfPathLeases(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		kind, path string
		want       bool
	}{
		"no link":        {kind: state.LeaseKindShell, want: true},
		"path lease":     {kind: state.LeaseKindPath, path: "/tmp/x", want: true},
		"shell lease":    {kind: state.LeaseKindShell, path: "/tmp/x"},
		"agent":          {path: "/tmp/x"},
		"relative path":  {kind: state.LeaseKindPath, path: "x"},
		"unclean path":   {kind: state.LeaseKindPath, path: "/tmp/../x"},
		"trailing slash": {kind: state.LeaseKindPath, path: "/tmp/x/"},
	} {
		attrs, err := leaseAttrs{Kind: test.kind}.withLink(test.path)
		if (err == nil) != test.want || (test.want && attrs.LinkPath != test.path) {
			t.Errorf("%s: attrs=%+v err=%v, want accepted=%v", name, attrs, err, test.want)
		}
	}
}
