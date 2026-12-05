package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/HappyOnigiri/WorktreeX/internal/domain"
)

// CompareVerifiedWorkspace は保存対象と同じ範囲をたどり、archive と保持した root の内容を照合する。
func CompareVerifiedWorkspace(ctx context.Context, verified *VerifiedWorkspaceSnapshot, owner *os.Root, relative string, excluded []string, linkCandidates ...string) error {
	bundle, err := domain.OpenRootAt(owner, relative)
	if err != nil {
		return err
	}
	defer func() { _ = bundle.Close() }()
	links, err := resolveBundleLinkExclusions(bundle, linkCandidates)
	if err != nil {
		return err
	}
	exclusions, err := normalizeWorkspaceExclusions(append(excluded, links...))
	if err != nil {
		return err
	}
	if _, err := verified.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	reader := tar.NewReader(verified.file)
	err = fs.WalkDir(bundle.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || name == "." {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if workspacePathExcluded(name, exclusions) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: extra workspace path %q", ErrSnapshotMismatch, name)
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrWorkspaceSnapshotIntegrity, err)
		}
		if header.Name != name {
			return fmt.Errorf("%w: workspace path %q, expected %q", ErrSnapshotMismatch, name, header.Name)
		}
		return compareWorkspaceEntry(bundle, entry, reader, header)
	})
	if err != nil {
		return err
	}
	header, err := reader.Next()
	if err == nil {
		return fmt.Errorf("%w: missing workspace path %q", ErrSnapshotMismatch, header.Name)
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: %w", ErrWorkspaceSnapshotIntegrity, err)
	}
	return verified.verifyUnchanged()
}

func compareWorkspaceEntry(bundle *os.Root, entry fs.DirEntry, reader *tar.Reader, header *tar.Header) error {
	info, err := entry.Info()
	if err != nil {
		return err
	}
	relative := filepath.FromSlash(header.Name)
	link := ""
	if info.Mode()&os.ModeSymlink != 0 {
		link, err = bundle.Readlink(relative)
		if err != nil {
			return err
		}
	}
	mismatch := fmt.Errorf("%w: workspace path %q", ErrSnapshotMismatch, header.Name)
	actual, err := tar.FileInfoHeader(info, link)
	if err != nil || actual.Typeflag != header.Typeflag || actual.Mode != header.Mode ||
		actual.Size != header.Size || link != header.Linkname {
		return mismatch
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	file, err := bundle.Open(relative)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return mismatch
	}
	want, got := sha256.New(), sha256.New()
	if _, err := io.Copy(want, reader); err != nil {
		return fmt.Errorf("%w: %w", ErrWorkspaceSnapshotIntegrity, err)
	}
	if _, err := io.Copy(got, file); err != nil {
		return err
	}
	if !bytes.Equal(want.Sum(nil), got.Sum(nil)) {
		return mismatch
	}
	return nil
}
