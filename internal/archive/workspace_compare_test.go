package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompareVerifiedWorkspaceChecksRetainedRootEntries(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	bundle := filepath.Join(root, "bundle")
	mustMkdir(t, bundle)
	mustMkdir(t, filepath.Join(bundle, "repo"))
	path := filepath.Join(bundle, "note")
	link := filepath.Join(bundle, "link")
	writeWorkspaceTestFile(t, path, "archived", 0o640)
	if err := os.Symlink("note", link); err != nil {
		t.Fatal(err)
	}
	owner, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	snapshot, err := SnapshotWorkspaceAt(ctx, bundle, root, testRootID, owner, "compare", []string{"repo"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	verified, err := OpenVerifiedWorkspaceSnapshotAt(ctx, root, owner, snapshot, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = verified.Close() }()
	compare := func() error { return CompareVerifiedWorkspace(ctx, verified, owner, "bundle", []string{"repo"}) }
	writeWorkspaceTestFile(t, filepath.Join(bundle, "repo", "ignored-by-root"), "repository bytes", 0o600)
	if err := compare(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		change func() error
		reset  func() error
	}{
		{"contents", func() error { return os.WriteFile(path, []byte("modified"), 0o640) }, func() error { return os.WriteFile(path, []byte("archived"), 0o640) }},
		{"mode", func() error { return os.Chmod(path, 0o600) }, func() error { return os.Chmod(path, 0o640) }},
		{"missing file", func() error { return os.Remove(path) }, func() error { return os.WriteFile(path, []byte("archived"), 0o640) }},
		{"extra file", func() error { return os.WriteFile(path+"-extra", nil, 0o600) }, func() error { return os.Remove(path + "-extra") }},
		{"symlink target", func() error { return replaceComparisonLink(link, "repo") }, func() error { return replaceComparisonLink(link, "note") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.change(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := tc.reset(); err != nil {
					t.Error(err)
				}
			}()
			if err := compare(); !errors.Is(err, ErrSnapshotMismatch) {
				t.Fatalf("compare after %s change: %v", tc.name, err)
			}
		})
	}
}

func replaceComparisonLink(path, target string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return os.Symlink(target, path)
}
