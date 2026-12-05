package archive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompareRepositoryLeavesIndexAndObjectsUntouched(t *testing.T) {
	repoPath, repo, manager, _ := archiveFixture(t)
	path := filepath.Join(repoPath, "tracked")
	ctx := context.Background()
	writeWorkspaceTestFile(t, path, "staged\n", 0o600)
	gitCommand(t, repoPath, "add", "tracked")
	writeWorkspaceTestFile(t, path, "archived\n", 0o600)
	snapshot, _, err := manager.SnapshotWithPersistence(ctx, repo, repoPath, "compare", time.Now().Add(time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(string(repo.CommonDir), "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	objects := gitCommand(t, repoPath, "count-objects", "-v")
	if err := manager.CompareRepository(ctx, repo, repoPath, snapshot, nil); err != nil {
		t.Fatal(err)
	}
	writeWorkspaceTestFile(t, path, "unarchived bytes\n", 0o600)
	if err := manager.CompareRepository(ctx, repo, repoPath, snapshot, nil); !errors.Is(err, ErrSnapshotMismatch) {
		t.Fatalf("comparison with altered bytes: %v", err)
	}
	after, err := os.ReadFile(index)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("retained index changed, read error=%v", err)
	}
	if got := gitCommand(t, repoPath, "count-objects", "-v"); got != objects {
		t.Fatalf("object store changed from %q to %q", objects, got)
	}
}
