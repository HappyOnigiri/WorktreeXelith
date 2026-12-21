package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// linkFixture は、貸出要求を記録する fake daemon と、その client を動かす実 repository を用意する。
func linkFixture(t *testing.T) (client Client, handler *launcherHandler, repo string, run func(Client) (int, string)) {
	t.Helper()
	client, handler, base, ctx := leaseFixture(t)
	client.Config.Worktree.Undefined = "cold"
	repo = probeWorktreeFixtureAt(t, filepath.Join(base, "source", "repo"))
	return client, handler, repo, func(client Client) (int, string) {
		exit := 0
		stdout := captureLeaseStdout(t, func() { exit = client.RunLeaseNewFrom(ctx, repo, nil, nil, false) })
		return exit, stdout
	}
}

func probeGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(output))
}

func recordedMethods(handler *launcherHandler) []string {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	return slices.Clone(handler.methods)
}

// 指定したパスは貸出先への symlink になり、daemon へは親の symlink を解決した絶対パスを送る。
func TestRunLeaseNewLinksTheRequestedPath(t *testing.T) {
	client, handler, repo, run := linkFixture(t)
	source := filepath.Dir(repo)
	if err := os.Symlink(source, filepath.Join(source, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ path, want string }{
		{"../new", filepath.Join(source, "new")},
		{"../missing/parents/new", filepath.Join(source, "missing", "parents", "new")},
		{filepath.Join(source, "alias", "aliased") + "/", filepath.Join(source, "aliased")},
		{"../empty", filepath.Join(source, "empty")},
	} {
		handler.mu.Lock()
		handler.leaseParams = nil
		handler.mu.Unlock()
		exit, stdout := run(client.WithLeaseLink(test.path))
		if exit != 0 || strings.TrimSpace(stdout) != handler.lease.Path {
			t.Fatalf("%s: exit=%d stdout=%q, want the leased path", test.path, exit, stdout)
		}
		if params := leaseRequest(t, handler); params.LeaseLinkPath != test.want {
			t.Fatalf("%s: lease_link_path=%q, want %q", test.path, params.LeaseLinkPath, test.want)
		}
		if target, err := os.Readlink(test.want); err != nil || target != handler.lease.Path {
			t.Fatalf("%s: link target=%q err=%v", test.path, target, err)
		}
	}
	if methods := recordedMethods(handler); slices.Contains(methods, "Release") || !slices.Contains(methods, "ConfirmLeaseLink") {
		t.Fatalf("methods=%v, want confirmed links without a release", methods)
	}
}

// 既にあるものは変更せず、貸出も取らない。
func TestRunLeaseNewRejectsAnOccupiedLinkBeforeLeasing(t *testing.T) {
	client, handler, repo, run := linkFixture(t)
	source := filepath.Dir(repo)
	if err := os.WriteFile(filepath.Join(source, "file"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(source, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../file", "../dangling", "../repo", "..", ".", ""} {
		if exit, stdout := run(client.WithLeaseLink(path)); exit != 1 || stdout != "" {
			t.Errorf("%q: exit=%d stdout=%q, want a failure", path, exit, stdout)
		}
	}
	if methods := recordedMethods(handler); slices.Contains(methods, "ResolveAndLease") {
		t.Fatalf("methods=%v, want no lease", methods)
	}
	if data, err := os.ReadFile(filepath.Join(source, "file")); err != nil || string(data) != "mine" {
		t.Fatalf("existing file=%q err=%v", data, err)
	}
	if target, err := os.Readlink(filepath.Join(source, "dangling")); err != nil || target != "nowhere" {
		t.Fatalf("existing link=%q err=%v", target, err)
	}
}

// 空文字と / は cwd に読み替えず、空の作業ディレクトリを残したまま拒否する。
func TestRunLeaseNewRejectsAnEmptyLinkInAnEmptyDirectory(t *testing.T) {
	client, handler, repo, _ := linkFixture(t)
	empty := filepath.Join(repo, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "/", "//"} {
		if exit := client.WithLeaseLink(path).RunLeaseNewFrom(context.Background(), empty, nil, nil, false); exit != 1 {
			t.Errorf("%q: exit=%d, want 1", path, exit)
		}
		if info, err := os.Lstat(empty); err != nil || !info.IsDir() {
			t.Fatalf("%q: working directory info=%v err=%v, want it untouched", path, info, err)
		}
	}
	if methods := recordedMethods(handler); slices.Contains(methods, "ResolveAndLease") {
		t.Fatalf("methods=%v, want no lease", methods)
	}
}

// 複数 repository の workspace 全体を 1 つのパスへ結び付けない。
func TestRunLeaseNewRejectsALinkOutsideARepository(t *testing.T) {
	client, handler, base, ctx := leaseFixture(t)
	if exit := client.WithLeaseLink("new").RunLeaseNewFrom(ctx, base, nil, nil, false); exit != 1 {
		t.Fatalf("exit=%d, want 1", exit)
	}
	if methods := recordedMethods(handler); slices.Contains(methods, "ResolveAndLease") {
		t.Fatalf("methods=%v, want no lease", methods)
	}
}

// symlink を作れなければ、渡せなかった貸出を返却する。
func TestRunLeaseNewReleasesTheLeaseWhenTheLinkFails(t *testing.T) {
	client, handler, repo, run := linkFixture(t)
	link := filepath.Join(filepath.Dir(repo), "new")
	handler.mu.Lock()
	handler.lease.Ready = false
	// 検証の後、準備を待つ間に別の誰かが同じパスを使った場合に当たる。
	handler.waitReadyHook = func(context.Context) error { return os.WriteFile(link, []byte("mine"), 0o600) }
	handler.mu.Unlock()
	if exit, stdout := run(client.WithLeaseLink(link)); exit != 1 || stdout != "" {
		t.Fatalf("exit=%d stdout=%q, want a failure", exit, stdout)
	}
	if reasons := releaseReasons(handler); len(reasons) != 1 || reasons[0] != "lease-setup-failed" {
		t.Fatalf("release reasons=%v, want lease-setup-failed", reasons)
	}
	if data, err := os.ReadFile(link); err != nil || string(data) != "mine" {
		t.Fatalf("path=%q err=%v, want the other file untouched", data, err)
	}
}

// 準備中に返却された貸出では daemon の後始末が先に終わっているので、作った symlink を自分で消す。
func TestRunLeaseNewRemovesTheLinkOfAReturnedLease(t *testing.T) {
	client, handler, repo, run := linkFixture(t)
	handler.mu.Lock()
	handler.confirmLinkErr = errors.New("the lease was returned")
	handler.mu.Unlock()
	link := filepath.Join(filepath.Dir(repo), "new")
	if exit, stdout := run(client.WithLeaseLink(link)); exit != 1 || stdout != "" {
		t.Fatalf("exit=%d stdout=%q, want a failure", exit, stdout)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("link err=%v, want it removed", err)
	}
}

// 起点は実行ディレクトリの Git で解決し、ローカルの同名ブランチが古くても remote 側の commit を使う。
func TestRunLeaseNewResolvesTheStartPoint(t *testing.T) {
	client, handler, repo, run := linkFixture(t)
	base := probeGitOutput(t, repo, "rev-parse", "HEAD")
	probeGitCommand(t, repo, "branch", "topic")
	probeGitCommand(t, repo, "tag", "-a", "v1", "-m", "tag")
	probeGitCommand(t, repo, "commit", "--allow-empty", "-m", "advance")
	head := probeGitOutput(t, repo, "rev-parse", "HEAD")
	probeGitCommand(t, repo, "update-ref", "refs/remotes/origin/topic", head)
	probeGitCommand(t, repo, "update-ref", "refs/remotes/origin/remote-only", base)
	for revision, want := range map[string]string{
		"HEAD": head, "HEAD~1": base, "v1": base, base[:12]: base, ":/initial": base,
		"topic": base, "origin/topic": head, "remote-only": base,
	} {
		handler.mu.Lock()
		handler.leaseParams = nil
		handler.mu.Unlock()
		if exit, _ := run(client.WithStartPoint(revision)); exit != 0 {
			t.Fatalf("%s: exit=%d", revision, exit)
		}
		if params := leaseRequest(t, handler); !slices.Equal(params.Commits, []string{want}) {
			t.Errorf("%s: commits=%v, want %s", revision, params.Commits, want)
		}
	}
	probeGitCommand(t, repo, "switch", "-q", "topic")
	probeGitCommand(t, repo, "switch", "-q", "main")
	handler.mu.Lock()
	handler.leaseParams, handler.methods = nil, nil
	handler.mu.Unlock()
	if exit, _ := run(client.WithStartPoint("-")); exit != 0 || !slices.Equal(leaseRequest(t, handler).Commits, []string{base}) {
		t.Fatalf("previous branch: exit=%d params=%+v, want %s", exit, leaseRequest(t, handler), base)
	}
	handler.mu.Lock()
	handler.methods = nil
	handler.mu.Unlock()
	for _, revision := range []string{"", "no-such-branch", "HEAD:tracked", "--all"} {
		if exit, stdout := run(client.WithStartPoint(revision)); exit != 1 || stdout != "" {
			t.Errorf("%q: exit=%d stdout=%q, want a failure", revision, exit, stdout)
		}
	}
	if methods := recordedMethods(handler); slices.Contains(methods, "ResolveAndLease") {
		t.Fatalf("methods=%v, want no lease for an unresolved start point", methods)
	}
}

// linked worktree で起点を指定した貸出はその worktree の HEAD を使うので、main worktree の HEAD で貸し出すとは案内しない。
func TestRunLeaseNewWithAStartPointSkipsTheLinkedWorktreeNotice(t *testing.T) {
	client, handler, repo, _ := linkFixture(t)
	linked := addLinkedWorktree(t, repo, "review", "second")
	lease := func(client Client) string {
		exit := 0
		stderr := captureStderrForLease(t, func() {
			captureLeaseStdout(t, func() { exit = client.RunLeaseNewFrom(context.Background(), linked, nil, nil, false) })
		})
		if exit != 0 {
			t.Fatalf("exit=%d stderr=%q", exit, stderr)
		}
		return stderr
	}
	if stderr := lease(client); !strings.Contains(stderr, linked) {
		t.Fatalf("stderr=%q, want the linked worktree notice without a start point", stderr)
	}
	handler.mu.Lock()
	handler.leaseParams = nil
	handler.mu.Unlock()
	if stderr := lease(client.WithStartPoint("HEAD")); strings.Contains(stderr, linked) {
		t.Fatalf("stderr=%q, want no linked worktree notice", stderr)
	}
	if params, want := leaseRequest(t, handler), probeGitOutput(t, linked, "rev-parse", "HEAD"); !slices.Equal(params.Commits, []string{want}) {
		t.Fatalf("commits=%v, want %s", params.Commits, want)
	}
}
