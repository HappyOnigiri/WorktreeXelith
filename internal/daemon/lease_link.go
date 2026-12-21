package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

// withLink は貸出先への symlink を置くパスを検証して attrs へ載せる。
// 後始末は記録したパスだけを根拠にするため、解釈の余地がない絶対パスに限る。
func (a leaseAttrs) withLink(path string) (leaseAttrs, error) {
	if path == "" {
		return a, nil
	}
	if a.Kind != state.LeaseKindPath {
		return leaseAttrs{}, errors.New("a lease link is only accepted for a path lease")
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return leaseAttrs{}, fmt.Errorf("lease link %q must be a clean absolute path", path)
	}
	a.LinkPath = path
	return a, nil
}

// cleanLeaseLinks は返却された貸出の symlink を消す。
// 失敗しても返却は進め、記録を残して周期処理で再試行する。
func (m *Manager) cleanLeaseLinks(ctx context.Context) {
	links, err := m.store.ReturnedLeaseLinks(ctx)
	if err != nil {
		m.log.Error("lease link reconciliation failed", "error", err)
		return
	}
	for _, link := range links {
		if err := m.cleanLeaseLink(ctx, link); err != nil {
			m.log.Error("lease link removal failed", "session_id", link.SessionID, "path", link.Path, "error", err)
		}
	}
}

// cleanLeaseLinksWithin は directory の配下に残る返却済みの symlink を消し、消せなかった理由を返す。
// 返却の記録と後始末の間に daemon が止まると SNAPSHOT ジョブが先に走り得るため、保存する側からも確かめる。
func (m *Manager) cleanLeaseLinksWithin(ctx context.Context, directory string) error {
	// 記録したパスは親の symlink を解決済みなので、比べる側も揃える。
	if resolved, err := filepath.EvalSymlinks(directory); err == nil {
		directory = resolved
	}
	links, err := m.store.ReturnedLeaseLinks(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, link := range links {
		if !domain.IsWithin(directory, link.Path) {
			continue
		}
		if err := m.cleanLeaseLink(ctx, link); err != nil {
			failures = append(failures, fmt.Errorf("remove lease link %s: %w", link.Path, err))
		}
	}
	return errors.Join(failures...)
}

func (m *Manager) cleanLeaseLink(ctx context.Context, link state.LeaseLink) error {
	slot, err := m.store.Slot(ctx, link.SlotID)
	if err != nil {
		return err
	}
	kind, err := m.store.SessionWorkspaceKind(ctx, link.SessionID)
	if err != nil {
		return err
	}
	repositories, err := m.store.SlotRepositories(ctx, link.SlotID)
	if err != nil {
		return err
	}
	if err := unlinkLeaseLink(link.Path, leasePath(slot.Path, kind, repositories)); err != nil {
		return err
	}
	return m.store.ClearLeaseLink(ctx, link)
}

// unlinkLeaseLink は path が target を指す symlink のときだけ、symlink 自体を消す。
// 無いパスと別のものに置き換わったパスは変更せず成功を返す。target の実体が無くても判定できるよう、文字列だけを比べる。
func unlinkLeaseLink(path, target string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	destination, err := os.Readlink(path)
	if err != nil {
		return err
	}
	if destination != target {
		return nil
	}
	// os.Remove は空のディレクトリも消すため、確認後に差し替えられた場合に備えて unlink を使う。
	if err := unix.Unlink(path); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "unlink", Path: path, Err: err}
	}
	return nil
}
