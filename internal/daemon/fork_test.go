package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/agent"
	"github.com/HappyOnigiri/WorktreeX/internal/rpc"
	"github.com/HappyOnigiri/WorktreeX/internal/testsupport"
)

func TestConcurrentForkLeasesBindAndArchiveIndependently(t *testing.T) {
	requireDaemonIntegration(t)
	f := runningManagerFixture(t, func(s *managerFixtureSetup) {
		s.Config.Pool.WarmPerWorkspace = 0
		s.Config.Discovery.ReconcileInterval.Duration = time.Hour
	})
	ctx := context.Background()
	repo := filepath.Join(f.Root, "repo")
	initGitRepo(t, repo)
	original, err := f.Manager.ResolveAndLease(ctx, repo, nil, "codex", os.Getpid(), leaseAttrs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := waitReady(ctx, f.Manager, 15*time.Second, original.SessionID, original.Token); err != nil {
		t.Fatal(err)
	}
	const originalID = "original-codex"
	if err := f.Manager.BindAgentSession(ctx, original.SessionID, original.Token, originalID); err != nil {
		t.Fatal(err)
	}
	base := gitOutput(t, repo, "rev-parse", "HEAD")
	gitRun(t, original.Path, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "original only")
	if err := os.WriteFile(filepath.Join(original.Path, "tracked.txt"), []byte("original work\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	socket := testsupport.SocketPath(t, "wxd.sock")
	serverCtx, cancel := context.WithCancel(ctx)
	server := &rpc.Server{Socket: socket, Handler: Handler{Manager: f.Manager}, Durable: f.Store}
	done := make(chan error, 1)
	go func() { done <- server.Serve(serverCtx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	testsupport.WaitForSocket(t, socket, done)
	client := rpc.Client{Socket: socket}
	params := rpc.ForkLeaseParams{WXSessionID: original.SessionID, Agent: "codex", AgentSessionID: originalID, ClientPID: os.Getpid()}
	type forkResult struct {
		reply ForkLeaseReply
		err   error
	}
	results := make(chan forkResult, 2)
	for range 2 {
		go func() {
			var reply ForkLeaseReply
			err := client.Call(ctx, "ForkLease", params, &reply)
			results <- forkResult{reply, err}
		}()
	}

	t.Setenv("WX_DAEMON_SOCKET", socket)
	t.Setenv("WX_FORK_SOURCE_ID", originalID)
	t.Setenv("WX_RECOVERY_DISCARDED", "")
	previous := original
	for i := range 2 {
		got := <-results
		fork := got.reply.Lease
		if got.err != nil || got.reply.SourceReleased || fork.Ready || fork.Route != RouteColdStart ||
			fork.Path == original.Path || fork.Path == previous.Path || fork.SessionID == original.SessionID || fork.SessionID == previous.SessionID {
			t.Fatalf("fork was not a separate PREPARE lease: session=%q route=%q err=%v", fork.SessionID, fork.Route, got.err)
		}
		previous = fork
		if err := waitReady(ctx, f.Manager, 15*time.Second, fork.SessionID, fork.Token); err != nil {
			t.Fatal(err)
		}
		if head := gitOutput(t, fork.Path, "rev-parse", "HEAD"); head != base {
			t.Fatalf("fork inherited HEAD %s, want workspace base %s", head, base)
		}
		if data, err := os.ReadFile(filepath.Join(fork.Path, "tracked.txt")); err != nil || string(data) != "base\n" {
			t.Fatalf("fork inherited working files: %q err=%v", data, err)
		}
		initial, err := f.Store.SessionByID(ctx, fork.SessionID)
		if err != nil || initial.ParentSessionID != "" || initial.PendingAgentSessionID != "" || initial.AgentSessionID != "" {
			t.Fatalf("fork reserved a resume mapping: session=%s err=%v", initial.ID, err)
		}

		t.Setenv("WX_SESSION_ID", fork.SessionID)
		t.Setenv("WX_SESSION_TOKEN", fork.Token)
		nativeID := fmt.Sprintf("fork-codex-%d", i)
		transcript := filepath.Join(t.TempDir(), "rollout.jsonl")
		payload := fmt.Sprintf(`{"source":"fork","session_id":%q,"transcript_path":%q}`, nativeID, transcript)
		for _, parent := range []string{"other-conversation", originalID} {
			record := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"forked_from_id\":%q}}\n", nativeID, parent)
			if err := os.WriteFile(transcript, []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
			err := agent.RunHook(ctx, "session-start", strings.NewReader(payload))
			if (err == nil) != (parent == originalID) {
				t.Fatalf("bind with fork parent %q: %v", parent, err)
			}
		}
		if err := agent.RunHook(ctx, "session-start", strings.NewReader(payload)); err != nil {
			t.Fatalf("repeated fork hook: %v", err)
		}
		replacement := nativeID + "-rewind"
		record := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"forked_from_id\":%q}}\n", replacement, nativeID)
		if err := os.WriteFile(transcript, []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		payload = fmt.Sprintf(`{"source":"fork","session_id":%q,"transcript_path":%q}`, replacement, transcript)
		if err := agent.RunHook(ctx, "session-start", strings.NewReader(payload)); err != nil {
			t.Fatalf("in-lease rewind hook: %v", err)
		}
		bound, err := f.Store.FindByAgentSession(ctx, "codex", replacement)
		if err != nil || bound.ID != fork.SessionID {
			t.Fatalf("fork native mapping: session=%s err=%v", bound.ID, err)
		}
		if err := f.Manager.Release(ctx, fork.SessionID, fork.Token, "client-exit"); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 10*time.Second, func() bool {
			session, err := f.Store.SessionByID(ctx, fork.SessionID)
			return err == nil && session.State == "ARCHIVED"
		})
	}
	source, err := f.Store.FindByAgentSession(ctx, "codex", originalID)
	if err != nil || source.ID != original.SessionID || source.State != "ACTIVE" {
		t.Fatalf("original mapping changed: session=%s state=%s err=%v", source.ID, source.State, err)
	}
	if data, err := os.ReadFile(filepath.Join(original.Path, "tracked.txt")); err != nil || string(data) != "original work\n" {
		t.Fatalf("original worktree changed: %q err=%v", data, err)
	}
}
