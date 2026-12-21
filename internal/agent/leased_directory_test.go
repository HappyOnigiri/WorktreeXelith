package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestPreToolUseDecisionChecksBranchAttachAfterRewrite は、書き換えて allow を返す前に、
// 貸出先でのブランチ attach を拒否することを確認する。貸出先はまだ無いので、ref は元のリポジトリで引く。
func TestPreToolUseDecisionChecksBranchAttachAfterRewrite(t *testing.T) {
	fixture := newBranchPolicyFixture(t)
	empty := filepath.Join(fixture.tmp, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, command, want string
	}{
		{"create in the new path", "git worktree add ../x && cd ../x && git checkout -b topic", "deny"},
		{"create with git -C", "git worktree add ../x; git -C ../x switch -c topic", "deny"},
		{"attach in a subdirectory", "git worktree add ../x && cd ../x/sub && git checkout other", "deny"},
		{"attach in an existing empty directory", "git worktree add " + empty + " && cd " + empty + " && git switch other", "deny"},
		{"attach in an expanded path", `git worktree add "$WT" && cd "$WT" && git switch other`, "deny"},
		{"attach in an empty directory that an expanded path may name", `git worktree add "$WT" && cd ` + empty + " && git switch other", "deny"},
		{"attach elsewhere", "git worktree add ../x && git switch other", "deny"},
		{"detach in the new path", "git worktree add ../x && cd ../x && git checkout --detach other", "allow"},
		{"commit in the new path", "git worktree add ../x && cd ../x && git checkout HEAD~0", "allow"},
		{"restore in the new path", "git worktree add ../x && cd ../x && git checkout -- tracked.txt", "allow"},
		{"no attach", `git worktree add -b topic "$WT" 2>&1 | tail -1; cd "$WT" && make test`, "allow"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{"cwd": fixture.detached, "tool_input": map[string]any{"command": test.command}})
			if err != nil {
				t.Fatal(err)
			}
			output, ok := preToolUseDecision(context.Background(), payload, fixture.detached, true)
			if got := output.HookSpecificOutput.PermissionDecision; !ok || got != test.want {
				t.Fatalf("managed decision=%q reason=%q, want %q", got, output.HookSpecificOutput.PermissionDecisionReason, test.want)
			}
			output, ok = preToolUseDecision(context.Background(), payload, fixture.detached, false)
			if got := output.HookSpecificOutput.PermissionDecision; !ok || got != "allow" {
				t.Fatalf("direct decision=%q, want allow", got)
			}
		})
	}
}
