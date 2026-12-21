package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/HappyOnigiri/WorktreeX/internal/daemon"
	"github.com/HappyOnigiri/WorktreeX/internal/gitx"
	"github.com/HappyOnigiri/WorktreeX/internal/i18n"
)

// WithStartPoint は wx new の起点を、実行ディレクトリで解決する revision で指定する。
// 空文字も指定として扱い、貸出前に拒否する。
func (c Client) WithStartPoint(revision string) Client {
	c.startPoint = &revision
	return c
}

// WithLeaseLink は wx new が貸出先への symlink を作るパスを指定する。
// 空文字も指定として扱い、貸出前に拒否する。
func (c Client) WithLeaseLink(path string) Client {
	c.leaseLink = &path
	return c
}

// resolveLeaseRequest は --start-point と --link を、貸出要求へ載せる commit と絶対パスへ解決する。
func (c Client) resolveLeaseRequest(ctx context.Context, cwd string, commits []string) (resolved []string, link string, err error) {
	runner := &gitx.Runner{Timeout: c.Config.System.Discovery.Timeout.Duration}
	if c.startPoint != nil {
		oid, err := resolveStartPoint(ctx, runner, cwd, *c.startPoint)
		if err != nil {
			return nil, "", err
		}
		commits = []string{oid}
	}
	if c.leaseLink != nil {
		// リポジトリの外では workspace 全体の貸出になり、1 つの worktree を表すパスへ結び付けられない。
		if _, err := runner.Run(ctx, cwd, "rev-parse", "--show-toplevel"); err != nil {
			return nil, "", i18n.WrapError(err, "cli.new.link_outside_repository", map[string]any{"Error": err.Error()})
		}
		if link, err = prepareLeaseLink(cwd, *c.leaseLink); err != nil {
			return nil, "", err
		}
	}
	return commits, link, nil
}

// resolveStartPoint は revision を cwd の Git で commit の完全な OID へ解決する。
// 解決できない単純なブランチ名は、git worktree add の remote の推測に合わせて origin のブランチとして引き直す。
func resolveStartPoint(ctx context.Context, runner *gitx.Runner, cwd, revision string) (string, error) {
	if revision == "" {
		return "", i18n.NewError("cli.new.start_point_empty", nil)
	}
	candidates := []string{revision}
	if revision == "-" {
		// git worktree add と同じく、直前にいたブランチの省略形として読む。
		candidates[0] = "@{-1}"
	} else if !strings.ContainsAny(revision, "~^:@{ ") && !strings.Contains(revision, "..") && !strings.HasPrefix(revision, "-") {
		candidates = append(candidates, "refs/remotes/origin/"+revision)
	}
	var failure error
	for _, candidate := range candidates {
		// :/<text> のような式は末尾に ^{commit} を付けると意味が変わるので、object 名を得てから commit へ剥がす。
		object, err := runner.Run(gitx.WithExpectedExitCodes(ctx, 1), cwd, "rev-parse", "--verify", "--quiet", "--end-of-options", candidate)
		if err == nil {
			object, err = runner.Run(ctx, cwd, "rev-parse", "--verify", strings.TrimSpace(object.Stdout)+"^{commit}")
			if err == nil {
				return strings.TrimSpace(object.Stdout), nil
			}
		}
		if failure == nil {
			failure = err
		}
	}
	return "", i18n.WrapError(failure, "cli.new.start_point_unresolved", map[string]any{"Revision": revision, "Error": failure.Error()})
}

// prepareLeaseLink は symlink を置くパスを検証し、親ディレクトリを作って、親の symlink を解決した絶対パスを返す。
// 既にあるものは、空のディレクトリを除いて変更しない。
// 途中の symlink と .. の解釈を OS に任せるため、親を解決するまで字句上の正規化をしない。
func prepareLeaseLink(cwd, path string) (string, error) {
	requested := path
	// 空のまま cwd に連結すると cwd 自体を指し、空の作業ディレクトリを symlink に置き換えてしまう。
	if path = strings.TrimRight(path, "/"); path == "" {
		return "", i18n.NewError("cli.new.link_invalid", map[string]any{"Path": strconv.Quote(requested)})
	}
	if !filepath.IsAbs(path) {
		path = cwd + "/" + path
	}
	separator := strings.LastIndex(path, "/")
	parent, base := path[:separator], path[separator+1:]
	if base == "" || base == "." || base == ".." {
		return "", i18n.NewError("cli.new.link_invalid", map[string]any{"Path": path})
	}
	if parent == "" {
		parent = "/"
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	link := filepath.Join(parent, base)
	info, err := os.Lstat(link)
	if errors.Is(err, os.ErrNotExist) {
		return link, nil
	}
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		entries, err := os.ReadDir(link)
		if err != nil {
			return "", err
		}
		if len(entries) == 0 {
			return link, nil
		}
	}
	return "", i18n.NewError("cli.new.link_exists", map[string]any{"Path": link})
}

// createLeaseLink は貸出先への symlink を作り、貸出がまだ使用中であることを確かめる。
// 準備中に親が終了すると daemon の後始末が先に終わっているので、その場合は作った symlink を自分で消す。
func (c Client) createLeaseLink(ctx context.Context, link string, lease daemon.Lease) error {
	// 空でないディレクトリとファイルには失敗し、続く Symlink が既存のパスとして報告する。
	_ = syscall.Rmdir(link)
	if err := os.Symlink(lease.Path, link); err != nil {
		return err
	}
	err := c.RPC.Call(ctx, "ConfirmLeaseLink", map[string]string{"session_id": lease.SessionID, "token": lease.Token}, nil)
	if err == nil {
		return nil
	}
	if target, readErr := os.Readlink(link); readErr == nil && target == lease.Path {
		if unlinkErr := syscall.Unlink(link); unlinkErr != nil {
			return errors.Join(err, fmt.Errorf("remove %s: %w", link, unlinkErr))
		}
	}
	return err
}
