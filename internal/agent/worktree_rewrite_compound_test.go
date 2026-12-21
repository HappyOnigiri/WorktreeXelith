package agent

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// compoundFixture は server と web の 2 repository を持つ workspace root と、その外の repository を作る。
func compoundFixture(t *testing.T) (root, outside string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err = filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{filepath.Join(root, "server", ".git"), filepath.Join(root, "web", ".git"), filepath.Join(outside, "repo", ".git")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return root, outside
}

// TestClassifyWorktreeAddCommandRewritesCompound は、連結の中の git worktree add だけをその場で置き換え、
// 前後のコマンドを原文のまま残すことを確認する。
func TestClassifyWorktreeAddCommandRewritesCompound(t *testing.T) {
	root, _ := compoundFixture(t)
	server := filepath.Join(root, "server")
	inServer := "(cd '" + server + "' && "
	tests := []struct {
		name, cwd, command, rewrite string
	}{
		{"pipe and branch creation", root, "cd " + server + " && git worktree add -b B /tmp/P origin/B 2>&1 | tail -5", "cd " + server + " && wx new --link /tmp/P --start-point origin/B 2>&1 | tail -5"},
		{"later commands in the original path", server, "git fetch -q\ngit worktree add --detach /tmp/P origin/main 2>&1 | tail -3\ncd /tmp/P && git merge origin/x", "git fetch -q\nwx new --link /tmp/P --start-point origin/main 2>&1 | tail -3\ncd /tmp/P && git merge origin/x"},
		{"semicolon", server, `git worktree add x; cd x`, `wx new --link x --start-point HEAD; cd x`},
		{"or", server, `git worktree add x || exit 1`, `wx new --link x --start-point HEAD || exit 1`},
		{"background", server, `git worktree add x & wait`, `wx new --link x --start-point HEAD & wait`},
		{"assigned path", server, `WT=$(mktemp -d)/wt; git worktree add "$WT" "$REV" && cd "$WT"`, `WT=$(mktemp -d)/wt; wx new --link "$WT" --start-point "$REV" && cd "$WT"`},
		{"subshell", root, `true && (cd server && git worktree add x)`, `true && (cd server && wx new --link x --start-point HEAD)`},
		{"subshell cd does not leak", server, `(cd /) && git worktree add x`, `(cd /) && wx new --link x --start-point HEAD`},
		{"background cd does not leak", server, `cd / & git worktree add x`, `cd / & wx new --link x --start-point HEAD`},
		{"condition", server, `if ! git worktree add x; then echo failed; fi`, `if ! wx new --link x --start-point HEAD; then echo failed; fi`},
		{"loop", server, `for b in a b; do git worktree add -b "$b" "../$b" "origin/$b"; done`, `for b in a b; do wx new --link "../$b" --start-point "origin/$b"; done`},
		{"case", server, `case $1 in a) git worktree add x;; (b) echo;; esac; git worktree add y`, `case $1 in a) wx new --link x --start-point HEAD;; (b) echo;; esac; wx new --link y --start-point HEAD`},
		{"group after a failed cd", root, `cd server || { echo missing; exit 1; }; git worktree add "$WT"`, `cd server || { echo missing; exit 1; }; wx new --link "$WT" --start-point HEAD`},
		{"two candidates", server, `git worktree add a HEAD && git worktree add b HEAD~1`, `wx new --link a --start-point HEAD && wx new --link b --start-point HEAD~1`},
		{"candidate inside an earlier worktree", server, `git worktree add ../a && cd ../a && git worktree add ../b`, `wx new --link ../a --start-point HEAD && cd ../a && wx new --link ../b --start-point HEAD`},
		{"candidate after a heredoc", server, "git worktree add a; cat <<'EOF'\ngit worktree add no\nEOF\ngit worktree add b", "wx new --link a --start-point HEAD; cat <<'EOF'\ngit worktree add no\nEOF\nwx new --link b --start-point HEAD"},
		{"process substitution", server, `git worktree add x > >(tee log) && ls`, `wx new --link x --start-point HEAD > >(tee log) && ls`},
		{"unrelated shell", server, `git worktree add x && bash ./setup.sh`, `wx new --link x --start-point HEAD && bash ./setup.sh`},
		{"repository option", root, `git -C server fetch | tail -2; git -C server worktree add ../x main && ls`, `git -C server fetch | tail -2; ` + inServer + `wx new --link ../x --start-point main) && ls`},
		{"repository option with a variable", root, `LC_ALL=C git -C server worktree add "$WT" 2>&1`, inServer + `LC_ALL=C wx new --link "$WT" --start-point HEAD) 2>&1`},
		{"repository option with a value that depends on the directory", root, `git -C server worktree add "$PWD/x" "$(git rev-parse HEAD)"`, `(set -- "$PWD/x" "$(git rev-parse HEAD)"; cd '` + server + `' && wx new --link "$1" --start-point "$2")`},
		{"repository option with a glob", root, `git -C server worktree add ../wt-* main`, `(set -- ../wt-* main; cd '` + server + `' && wx new --link "$1" --start-point "$2")`},
		{"literal repository option after an unknown cd", root, "cd \"$X\"; git -C " + server + " worktree add /tmp/x", "cd \"$X\"; " + inServer + "wx new --link /tmp/x --start-point HEAD)"},
		{"command cd", root, `command -p -- cd server && git worktree add x`, `command -p -- cd server && wx new --link x --start-point HEAD`},
		{"mentioned in echo", server, `git worktree add x && echo git worktree add done`, `wx new --link x --start-point HEAD && echo git worktree add done`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			verdict := classifyWorktreeAddCommand(test.command, worktreeAddLocation{cwd: test.cwd, root: root})
			if verdict.command != test.rewrite {
				t.Fatalf("verdict=(decision=%d command=%q reason=%q), want %q", verdict.decision, verdict.command, verdict.reason, test.rewrite)
			}
		})
	}
}

// TestClassifyWorktreeAddCommandKeepsUnresolvedFormsDenied は、実行先のリポジトリを決められない形と、
// 別の shell やコマンドに包まれた形を拒否することを確認する。
func TestClassifyWorktreeAddCommandKeepsUnresolvedFormsDenied(t *testing.T) {
	root, outside := compoundFixture(t)
	server := filepath.Join(root, "server")
	elsewhere := filepath.Join(outside, "repo")
	tests := []struct {
		name, cwd, command, reason string
	}{
		{"cd out of the workspace", root, "cd " + elsewhere + ` && git worktree add "$WT" 3139d39`, denyReasonWorkingDirectory},
		{"cd to an expanded directory", root, `cd "$REPO" && git worktree add "$WT"`, denyReasonWorkingDirectory},
		{"bare cd", server, `cd && git worktree add x`, denyReasonWorkingDirectory},
		{"relative cd without cwd", "", `cd server && git worktree add "$WT"`, denyReasonWorkingDirectory},
		{"cd to a directory outside any repository", server, `cd .. && git worktree add "$WT"`, denyReasonWorkingDirectory},
		{"cwd outside any repository", root, `git worktree add x`, denyReasonWorkingDirectory},
		{"conditional cd out of the workspace", server, "true && cd " + elsewhere + "; git worktree add x", denyReasonWorkingDirectory},
		{"cd out of the workspace after or", server, "false || cd " + elsewhere + "; git worktree add x", denyReasonWorkingDirectory},
		{"cd out of the workspace in a condition", server, "if true; then cd " + elsewhere + "; fi; git worktree add x", denyReasonWorkingDirectory},
		{"cd out of the workspace in a pipe", server, "cd " + elsewhere + " | cat; git worktree add x", denyReasonWorkingDirectory},
		{"cd out of the workspace in the next iteration", server, "for b in a b; do git worktree add $b; cd " + elsewhere + "; done", denyReasonWorkingDirectory},
		{"function body", server, `add() { git worktree add x; }; add`, denyReasonWorkingDirectory},
		{"function keyword", server, `git worktree add a; function add { git worktree add x; }; add`, denyReasonWrapped},
		{"pushd", root, `pushd server && git worktree add x`, denyReasonWorkingDirectory},
		{"source with a dot", server, `. ./env.sh && git worktree add "$WT"`, denyReasonWorkingDirectory},
		{"ambiguous repository option", root, `true && cd web; git -C ../server worktree add x`, denyReasonDirectory},
		{"directory option outside the workspace", server, "git -C " + elsewhere + " worktree add x && ls", denyReasonDirectory},
		{"candidate in a substitution", server, `git worktree add a && echo "$(git worktree add y)"`, denyReasonWrapped},
		{"candidate in an unquoted substitution", server, `X=$(git worktree add y)`, denyReasonWrapped},
		{"candidate in a nested substitution", server, `git worktree add a $(echo $(git worktree add y))`, denyReasonWrapped},
		{"array", server, `cmd=(git worktree add y); "${cmd[@]}"`, denyReasonWrapped},
		{"nested shell after the candidate", server, `git worktree add a && sh -c 'git worktree add y'`, denyReasonWrapped},
		{"nested shell behind env", server, `git worktree add a && env FOO=1 sh -c 'git worktree add y'`, denyReasonWrapped},
		{"eval of the candidate", server, `git worktree add a && eval 'git worktree add y'`, denyReasonWrapped},
		{"heredoc for a nested shell", server, "git worktree add a && bash <<'EOF'\ngit worktree add y\nEOF", denyReasonWrapped},
		{"candidate behind nohup", server, `git worktree add a && nohup git worktree add y HEAD`, denyReasonWrapped},
		{"candidate behind xargs", server, `git worktree add a; echo y | xargs git worktree add`, denyReasonWrapped},
		{"one unsupported candidate", server, `git worktree add a && git worktree add --orphan b`, denyReasonOrphan},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			verdict := classifyWorktreeAddCommand(test.command, worktreeAddLocation{cwd: test.cwd, root: root})
			if verdict.decision != worktreeAddDeny || verdict.reason != test.reason {
				t.Fatalf("verdict=(decision=%d command=%q reason=%q), want deny %q", verdict.decision, verdict.command, verdict.reason, test.reason)
			}
		})
	}
}

// TestPreToolUseDecisionRunsRewrittenCommand は、書き換え後の command が元の引数を wx new へ渡し、
// 後続のコマンドが元のパスを使えることを Bash で確認する。
func TestPreToolUseDecisionRunsRewrittenCommand(t *testing.T) {
	root, _ := compoundFixture(t)
	server := filepath.Join(root, "server")
	leased := filepath.Join(root, "lease with space")
	if err := os.Mkdir(leased, 0o700); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"cwd": root, "tool_input": map[string]string{
		"command": `git -C server worktree add -b topic "$PWD/new tree" "$(printf %s origin/main)" 2>&1 | cat; cd "new tree" && pwd -P`,
	}})
	if err != nil {
		t.Fatal(err)
	}
	output, ok := preToolUseDecision(t.Context(), payload, root, true)
	if !ok || output.HookSpecificOutput.PermissionDecision != "allow" || output.HookSpecificOutput.AdditionalContext != rewriteContext {
		t.Fatalf("hook decision = %+v, want allow", output.HookSpecificOutput)
	}
	var rewritten string
	if err := json.Unmarshal(output.HookSpecificOutput.UpdatedInput["command"], &rewritten); err != nil {
		t.Fatal(err)
	}
	stub := "wx() { printf '%s|' \"$PWD\" \"$@\"; echo; ln -s \"$WX_TEST_LEASE\" \"$3\"; }\n"
	cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", stub+rewritten)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "BASH_ENV=", "PWD="+root, "WX_TEST_LEASE="+leased)
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Bash error = %v output=%q", err, got)
	}
	want := strings.Join([]string{server, "new", "--link", root + "/new tree", "--start-point", "origin/main"}, "|") + "|\n" + leased + "\n"
	if string(got) != want {
		t.Fatalf("Bash output = %q, want %q", got, want)
	}
}

// TestRewrittenPayloadKeepsThePayloadWhenItCannotBeDecoded は、組み立てられない payload を元のまま返すことを確認する。
func TestRewrittenPayloadKeepsThePayloadWhenItCannotBeDecoded(t *testing.T) {
	if got := string(rewrittenPayload([]byte("{"), map[string]json.RawMessage{"command": json.RawMessage(`"x"`)})); got != "{" {
		t.Fatalf("rewrittenPayload=%q, want the original payload", got)
	}
}
