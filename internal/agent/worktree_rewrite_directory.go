package agent

import (
	"os"
	"path/filepath"
	"strings"
)

// worktreeAddLocation は git -C を解決する起点で、payload の cwd と書き換えの境界である workspace root を持つ。
type worktreeAddLocation struct {
	cwd, root string
}

// repositoryDirectory は git -C の値を、wx new を実行するディレクトリの実パスへ解決する。
// issue が空でなければ deny の理由である。
// multi-repository workspace でも `repo=` セレクタへは写さず、そのディレクトリで wx new を実行する。
// slot 内のディレクトリ名は source 側の repository 名と一致する保証がなく、git -C が作るのも
// その repository 単独の worktree であり、wx new はリポジトリ内で実行すると単独の repository を貸し出すためである。
// commentlint:allow-long -- セレクタへ写さない理由を残す
func (l worktreeAddLocation) repositoryDirectory(word shellWord) (directory, issue string) {
	if word.expanded {
		return "", denyReasonExpandedDirectory
	}
	if l.cwd == "" && !filepath.IsAbs(word.value) && !word.tilde {
		return "", denyReasonDirectory
	}
	resolved := resolvePolicyDirectory(word.policyWord(), l.cwd)
	if resolved == "" || !l.containsRepository(resolved) {
		return "", denyReasonDirectory
	}
	return resolved, ""
}

// containsRepository は実パスの directory が workspace 内のリポジトリにあるかを返す。
func (l worktreeAddLocation) containsRepository(directory string) bool {
	if l.root == "" {
		return false
	}
	root, err := filepath.EvalSymlinks(l.root)
	return err == nil && withinDirectory(root, directory) && insideRepository(directory, root)
}

func withinDirectory(root, target string) bool {
	return target == root || strings.HasPrefix(target, root+string(filepath.Separator))
}

// insideRepository は target から root までの祖先に `.git` があるかを返す。
// wx new はその位置から git rev-parse --show-toplevel で repository を引くので、toplevel である必要はない。
func insideRepository(target, root string) bool {
	for directory := target; ; directory = filepath.Dir(directory) {
		if _, err := os.Lstat(filepath.Join(directory, ".git")); err == nil {
			return true
		}
		if directory == root || directory == filepath.Dir(directory) {
			return false
		}
	}
}

// shellSingleQuote は POSIX shell の単一引用符で value を囲む。
func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
