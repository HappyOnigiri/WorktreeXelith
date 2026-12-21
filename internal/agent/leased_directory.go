package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// leasedDirectoryPrefix は、解析時点ではまだ無い貸出先を表すディレクトリの接頭辞で、後ろに leases の添字が続く。
const leasedDirectoryPrefix = "\x00"

// leasedWorktree は書き換えた git worktree add の元のパスと、それを実行するディレクトリである。
type leasedWorktree struct {
	path, repository string
}

// policyDirectories は cd と git -C の行き先を解決する。
// ゼロ値は貸出先を持たず、実在するディレクトリだけを解決する。
type policyDirectories struct {
	leases []leasedWorktree
	// unnamed は、展開などのためパスを静的に決められない貸出先があることを表す。
	unnamed bool
}

func (d *policyDirectories) add(path commandWord, repository string) {
	resolved := ""
	if repository != "" && !isLeasedDirectory(repository) {
		resolved = literalWorktreePath(path, repository)
	}
	if resolved == "" {
		d.unnamed = true
		return
	}
	d.leases = append(d.leases, leasedWorktree{path: resolved, repository: repository})
}

func isLeasedDirectory(directory string) bool {
	return strings.HasPrefix(directory, leasedDirectoryPrefix)
}

// lease は isLeasedDirectory が真の directory が指す貸出先を返す。
func (d policyDirectories) lease(directory string) leasedWorktree {
	index, _ := strconv.Atoi(strings.TrimPrefix(directory, leasedDirectoryPrefix))
	return d.leases[index]
}

// resolve は path を base から解決した実パスか、貸出先を表す文字列を返す。解決できなければ空を返す。
func (d policyDirectories) resolve(path commandWord, base string) string {
	absolute := filepath.IsAbs(path.value) || path.tilde
	if isLeasedDirectory(base) {
		if !absolute {
			if path.static() && path.value != "" && !slices.Contains(strings.Split(path.value, "/"), "..") {
				return base
			}
			return ""
		}
		base = string(filepath.Separator)
	}
	if leased := d.containing(literalWorktreePath(path, base)); leased != "" {
		return leased
	}
	resolved := resolvePolicyDirectory(path, base)
	if leased := d.containing(resolved); leased != "" {
		return leased
	}
	if d.unnamed && resolved != "" {
		// wx new --link が置き換えるのは空のディレクトリだけなので、貸出先になり得る場所はこれで見分けられる。
		if entries, err := os.ReadDir(resolved); err != nil || len(entries) == 0 {
			return ""
		}
	}
	return resolved
}

func (d policyDirectories) containing(path string) string {
	if path == "" {
		return ""
	}
	for index, lease := range d.leases {
		if withinDirectory(lease.path, path) {
			return leasedDirectoryPrefix + strconv.Itoa(index)
		}
	}
	return ""
}

// literalWorktreePath は、まだ無くてもよい path を base から解決した絶対パスを返す。静的に決められなければ空を返す。
// 親の symlink によって意味が変わる .. は、実パスにした base から始まる相対パスの先頭でだけ受け付ける。
func literalWorktreePath(word commandWord, base string) string {
	value := word.value
	if value == "" || !word.static() {
		return ""
	}
	if word.tilde {
		home, err := os.UserHomeDir()
		if err != nil || (value != "~" && !strings.HasPrefix(value, "~/")) {
			return ""
		}
		value = home + value[1:]
	}
	named := false
	for _, component := range strings.Split(value, "/") {
		if component == ".." && (named || filepath.IsAbs(value)) {
			return ""
		}
		named = named || (component != "" && component != "." && component != "..")
	}
	if !filepath.IsAbs(value) {
		physical, err := filepath.EvalSymlinks(base)
		if err != nil {
			return ""
		}
		value = filepath.Join(physical, value)
	}
	value = filepath.Clean(value)
	parent := resolveLiteralWorktreePath(filepath.Dir(value))
	if parent == "" {
		return ""
	}
	return filepath.Join(parent, filepath.Base(value))
}

// resolveLiteralWorktreePath は実在する祖先の実パスに、未作成の末尾を付け直す。
func resolveLiteralWorktreePath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved
	}
	if !errors.Is(err, os.ErrNotExist) || path == filepath.Dir(path) {
		return ""
	}
	// リンク切れのパスを未作成のディレクトリと同じように扱わない。
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return ""
	}
	parent := resolveLiteralWorktreePath(filepath.Dir(path))
	if parent == "" {
		return ""
	}
	return filepath.Join(parent, filepath.Base(path))
}
