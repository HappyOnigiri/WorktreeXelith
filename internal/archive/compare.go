package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/gitx"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

// ErrSnapshotMismatch は保持 worktree の内容が保存時から変わったことを表す。
var ErrSnapshotMismatch = errors.New("retained worktree differs from snapshot")

type snapshotComparison struct {
	submodules []state.SubmoduleSnapshot
}

// CompareRepository は snapshot と同じ規則で Git の状態を読み取り、元の index や object store に書かずに照合する。
// 呼び出し側は slot の所有権検証と排他を済ませておく。
func (m *Manager) CompareRepository(ctx context.Context, repo discovery.Repository, target string, want state.Snapshot, submodules []state.SubmoduleSnapshot) error {
	return m.Git.WithCommonDirLock(ctx, string(repo.CommonDir), func(ctx context.Context) error {
		if err := m.verifyRecoveryRefs(ctx, repo, want, submodules); err != nil {
			return err
		}
		got, unsaved, capsules, err := m.snapshotObjects(ctx, repo, target, want.SessionID, time.Time{}, &snapshotComparison{submodules})
		if err != nil {
			return err
		}
		for _, entry := range unsaved {
			return fmt.Errorf("%w: submodule %q (%s)", ErrSnapshotMismatch, entry.Path, strings.Join(entry.Reasons, ", "))
		}
		for _, check := range []struct{ name, got, want string }{
			{"HEAD", got.HeadOID, want.HeadOID},
			{"index", got.IndexTreeOID, want.IndexTreeOID},
			{"worktree", got.WorktreeOID, want.WorktreeOID},
			{"operation state", got.GitStateOID, want.GitStateOID},
			{"conflict stages", got.ConflictOID, want.ConflictOID},
		} {
			if check.got != check.want {
				return fmt.Errorf("%w: %s", ErrSnapshotMismatch, check.name)
			}
		}
		expected := make(map[string]state.SubmoduleSnapshot, len(submodules))
		for _, sub := range submodules {
			expected[sub.Path] = sub
		}
		for _, capsule := range capsules {
			if saved := expected[capsule.Path]; saved.CapsuleOID != capsule.CapsuleOID || saved.HeadRef != capsule.HeadRef {
				return fmt.Errorf("%w: submodule %q", ErrSnapshotMismatch, capsule.Path)
			}
			delete(expected, capsule.Path)
		}
		for _, sub := range submodules {
			if _, missing := expected[sub.Path]; missing {
				return fmt.Errorf("%w: missing submodule state for %q", ErrSnapshotMismatch, sub.Path)
			}
		}
		return nil
	})
}

func outputOf(run gitRunFunc) gitValueFunc {
	return func(env []string, args ...string) (string, error) {
		result, err := run(env, nil, args...)
		return strings.TrimSpace(result.Stdout), err
	}
}

// scratchGit は snapshot の object 書き込みを隔離する。元 index は write-tree が必要なときだけ複製する。
func scratchGit(original gitRunFunc) (gitRunFunc, func(), error) {
	value := outputOf(original)
	objects, err := value(nil, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp("", "wx-compare-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := os.Mkdir(filepath.Join(dir, "objects"), 0o700); err != nil {
		cleanup()
		return nil, nil, err
	}
	tempIndex := ""
	run := func(env []string, input []byte, args ...string) (gitx.Result, error) {
		if len(args) == 1 && args[0] == "write-tree" && !slices.ContainsFunc(env, func(v string) bool {
			return strings.HasPrefix(v, "GIT_INDEX_FILE=")
		}) {
			if tempIndex == "" {
				index, err := value(nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
				if err != nil {
					return gitx.Result{}, err
				}
				target := filepath.Join(dir, "index")
				if err := copyGitIndex(index, target); err != nil {
					return gitx.Result{}, err
				}
				tempIndex = target
			}
			env = append([]string{"GIT_INDEX_FILE=" + tempIndex}, env...)
		}
		// Git は C 形式に quote した alternates を解釈する。区切り文字を含む path も 1 件として渡す。
		env = append([]string{
			"GIT_OBJECT_DIRECTORY=" + filepath.Join(dir, "objects"),
			fmt.Sprintf("GIT_ALTERNATE_OBJECT_DIRECTORIES=%q", objects),
		}, env...)
		args = append([]string{"-c", "core.splitIndex=false", "-c", "lfs.storage=" + filepath.Join(dir, "lfs")}, args...)
		return original(env, input, args...)
	}
	return run, cleanup, nil
}

func copyGitIndex(source, target string) error {
	index, err := os.Open(source)
	if errors.Is(err, os.ErrNotExist) {
		return os.WriteFile(target, nil, 0o600)
	}
	if err != nil {
		return err
	}
	defer func() { _ = index.Close() }()
	copy, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(copy, index)
	return errors.Join(err, copy.Close())
}
