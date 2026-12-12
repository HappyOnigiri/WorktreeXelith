package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

// RepositoryPlacements はGit外から配置するcopy/linkをfile単位で返す。
func (p *Preparer) RepositoryPlacements(ctx context.Context, repo discovery.Repository, oid string) ([]state.Placement, error) {
	tree, err := p.ListTreeLeaves(ctx, repo, oid)
	if err != nil {
		return nil, err
	}
	return p.RepositoryPlacementsInTree(ctx, repo, tree)
}

// RepositoryPlacementsInTree は列挙済みのtreeを使うRepositoryPlacementsで、同じtreeを読む他の検査と列挙を共有する。
func (p *Preparer) RepositoryPlacementsInTree(ctx context.Context, repo discovery.Repository, tree TreeLeaves) ([]state.Placement, error) {
	mainPath := string(repo.MainPath)
	sourceRoot, err := openPinnedRepositoryRoot(mainPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sourceRoot.Close() }()
	rules, err := p.resolveRepositoryRules(repo, sourceRoot)
	if err != nil {
		return nil, err
	}
	tracked := tree.paths
	placements := make(map[string]state.Placement)
	for _, root := range rules.copyRules() {
		clean, err := safeRelative(root)
		if err != nil {
			return nil, err
		}
		if err := p.planRepositoryCopy(repo, tracked, sourceRoot, clean, clean, placements); err != nil {
			return nil, err
		}
	}
	links, err := inspectLinkSources(sourceRoot, rules.links)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, link := range links {
		if link.present && !tracked[filepath.Clean(link.relative)] {
			paths = append(paths, link.relative)
		}
	}
	ignored, err := ignoredPaths(ctx, p.Git, sourceRoot, paths)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		if ignored[path] {
			placements[path] = state.Placement{RepositoryID: string(repo.ID), RelativePath: path, Kind: "link", SourcePath: filepath.Join(mainPath, path)}
		}
	}
	return sortedPlacements(placements), verifyPinnedRepositoryPath(sourceRoot, mainPath)
}

func (p *Preparer) planRepositoryCopy(repo discovery.Repository, tracked map[string]bool, sourceRoot *os.Root, name, relative string, out map[string]state.Placement) error {
	info, err := sourceRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if info.IsDir() {
		// 子ごとに祖先を開き直さず、物理ディレクトリを固定して直下の名前だけを渡す。
		child, err := domain.OpenRootAt(sourceRoot, name)
		if err != nil {
			return err
		}
		defer func() { _ = child.Close() }()
		directory, err := child.Open(".")
		if err != nil {
			return err
		}
		names, readErr := directory.Readdirnames(-1)
		closeErr := directory.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		sort.Strings(names)
		for _, name := range names {
			if err := p.planRepositoryCopy(repo, tracked, child, name, filepath.Join(relative, name), out); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if tracked[filepath.Clean(relative)] {
		return nil
	}
	hash, err := hashRootFile(sourceRoot, name)
	if err != nil {
		return err
	}
	out[relative] = state.Placement{RepositoryID: string(repo.ID), RelativePath: relative, Kind: "copy", SourcePath: filepath.Join(string(repo.MainPath), relative), ContentSHA256: hash}
	return nil
}

// trackedPathsAt は要求 OID の tree にある path 全体を一度の ls-tree で読む。
// 候補1件ごとに Git を起動すると、大きな repository では起動費用が候補数だけ積み上がる。
func (p *Preparer) trackedPathsAt(ctx context.Context, repo discovery.Repository, oid string) (map[string]bool, error) {
	result, err := p.Git.Run(ctx, string(repo.MainPath), "ls-tree", "-r", "--name-only", "-z", oid)
	if err != nil {
		return nil, err
	}
	tracked := map[string]bool{}
	for _, path := range strings.Split(result.Stdout, "\x00") {
		if path == "" {
			continue
		}
		tracked[filepath.Clean(path)] = true
	}
	return tracked, nil
}

func RootPlacements(source string, rules RootRules) ([]state.Placement, error) {
	source = filepath.Clean(source)
	root, err := OpenPhysicalRoot(source)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	copyNames, explicit, err := workspaceRootCopyPlan(rules)
	if err != nil {
		return nil, err
	}
	if err := validateRuleConflicts(copyNames, rules.Link); err != nil {
		return nil, err
	}
	present, err := validateWorkspaceRootCopySources(nil, root, source, copyNames, explicit)
	if err != nil {
		return nil, err
	}
	out := map[string]state.Placement{}
	for _, name := range copyNames {
		clean, err := safeRelative(name)
		if err != nil {
			return nil, err
		}
		if present[clean] {
			if err := planRootCopies(root, source, clean, "", out); err != nil {
				return nil, err
			}
		}
	}
	for _, name := range rules.Link {
		clean, err := safeRelative(name)
		if err != nil {
			return nil, err
		}
		if _, err := domain.PhysicalPathInfo(root, clean); err != nil {
			if errors.Is(err, domain.ErrSymlinkPath) {
				continue
			}
			return nil, err
		}
		out[clean] = state.Placement{RelativePath: clean, Kind: "link", SourcePath: filepath.Join(source, clean)}
	}
	return sortedPlacements(out), nil
}

// MaterializedPlacements はsource側の計画を、準備済みworktreeへ実際に配置された項目へ絞る。
func (p *Preparer) MaterializedPlacements(target string, planned []state.Placement) ([]state.Placement, error) {
	root, err := p.destinationRoot(target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return ExistingPlacements(root, planned, true)
}

// RecordMaterializedPlacements は準備済みworktreeの実体から配置履歴を作る。
func (p *Preparer) RecordMaterializedPlacements(target string, placed []state.Placement) ([]state.Placement, error) {
	root, err := p.destinationRoot(target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return RecordPlacements(root, placed)
}

// RecordPlacements は配置に使った計画を実体と突き合わせ、記録する配置履歴を確定する。
// copyのContentSHA256は配置先から読む。sourceを読み直すと、準備中にsourceが変わった場合に実体と食い違う記録になる。
// 配置時に見送ったlinkは実体が無いので記録から落とす。
func RecordPlacements(root *os.Root, placed []state.Placement) ([]state.Placement, error) {
	if root == nil {
		return nil, errors.New("placement destination is nil")
	}
	out := make([]state.Placement, 0, len(placed))
	for _, placement := range placed {
		info, err := root.Lstat(placement.RelativePath)
		if errors.Is(err, os.ErrNotExist) && placement.Kind == "link" {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect materialized placement %s: %w", placement.RelativePath, err)
		}
		switch placement.Kind {
		case "link":
			if info.Mode()&os.ModeSymlink == 0 {
				return nil, fmt.Errorf("materialized link %s changed shape", placement.RelativePath)
			}
			target, err := root.Readlink(placement.RelativePath)
			if err != nil || target != placement.SourcePath {
				return nil, fmt.Errorf("materialized link %s changed target", placement.RelativePath)
			}
		case "copy":
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("materialized copy %s changed shape", placement.RelativePath)
			}
			hash, err := hashRootFile(root, placement.RelativePath)
			if err != nil {
				return nil, fmt.Errorf("hash materialized copy %s: %w", placement.RelativePath, err)
			}
			placement.ContentSHA256 = hash
		default:
			return nil, fmt.Errorf("unknown placement kind %q", placement.Kind)
		}
		out = append(out, placement)
	}
	return out, nil
}

// ExistingPlacements は配置計画を実体と照合し、指定時は意図的に省略されたlinkを許容する。
func ExistingPlacements(root *os.Root, planned []state.Placement, allowMissingLinks bool) ([]state.Placement, error) {
	if root == nil {
		return nil, errors.New("placement destination is nil")
	}
	out := make([]state.Placement, 0, len(planned))
	for _, placement := range planned {
		_, err := root.Lstat(placement.RelativePath)
		if errors.Is(err, os.ErrNotExist) && allowMissingLinks && placement.Kind == "link" {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect materialized placement %s: %w", placement.RelativePath, err)
		}
		if err := validateRecordedPlacements(root, []state.Placement{placement}); err != nil {
			return nil, err
		}
		out = append(out, placement)
	}
	return out, nil
}

func planRootCopies(root *os.Root, source, relative, repositoryID string, out map[string]state.Placement) error {
	info, err := root.Lstat(relative)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if info.IsDir() {
		directory, err := root.OpenFile(relative, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		names, readErr := directory.Readdirnames(-1)
		_ = directory.Close()
		if readErr != nil {
			return readErr
		}
		sort.Strings(names)
		for _, name := range names {
			if err := planRootCopies(root, source, filepath.Join(relative, name), repositoryID, out); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	hash, err := hashRootFile(root, relative)
	if err != nil {
		return err
	}
	out[relative] = state.Placement{RepositoryID: repositoryID, RelativePath: relative, Kind: "copy", SourcePath: filepath.Join(source, relative), ContentSHA256: hash}
	return nil
}

func hashRootFile(root *os.Root, relative string) (string, error) {
	file, err := root.Open(relative)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	if err := hashFileContents(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sortedPlacements(values map[string]state.Placement) []state.Placement {
	out := make([]state.Placement, 0, len(values))
	for _, placement := range values {
		out = append(out, placement)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RepositoryID == out[j].RepositoryID {
			return out[i].RelativePath < out[j].RelativePath
		}
		return out[i].RepositoryID < out[j].RepositoryID
	})
	return out
}

func placementKey(placement state.Placement) string {
	return placement.RepositoryID + "\x00" + filepath.Clean(placement.RelativePath)
}
