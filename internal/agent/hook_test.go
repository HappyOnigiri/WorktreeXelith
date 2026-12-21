package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/rpc"
	"github.com/HappyOnigiri/WorktreeX/internal/testsupport"
)

type recordingHandler struct {
	mu       sync.Mutex
	methods  []string
	params   []json.RawMessage
	response any
	err      error
	// state は LeaseProgress が返す slot の状態で、空なら READY とする。
	state string
}

type failingHookReader struct{}

func (failingHookReader) Read([]byte) (int, error) { return 0, errors.New("read fault") }

func (h *recordingHandler) Handle(_ context.Context, method string, params json.RawMessage) (any, error) {
	h.mu.Lock()
	h.methods = append(h.methods, method)
	h.params = append(h.params, append(json.RawMessage(nil), params...))
	response := h.response
	err := h.err
	state := h.state
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if method == "LeaseProgress" && response == nil {
		if state == "" {
			state = "READY"
		}
		return map[string]string{"state": state}, nil
	}
	if response != nil {
		return response, nil
	}
	return map[string]bool{"ok": true}, nil
}

// paramsFor は method の最初の記録済み呼び出しの request body を返す。未呼び出しなら nil。
func (h *recordingHandler) paramsFor(method string) json.RawMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, m := range h.methods {
		if m == method {
			return h.params[i]
		}
	}
	return nil
}

func (h *recordingHandler) methodsSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.methods...)
}

func startHookServer(t *testing.T, handler rpc.Handler) context.Context {
	t.Helper()
	socket := testsupport.SocketPath(t, "wxd.sock")
	ctx, cancel := context.WithCancel(context.Background())
	server := &rpc.Server{Socket: socket, Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	testsupport.WaitForSocket(t, socket, done)
	t.Setenv("WX_DAEMON_SOCKET", socket)
	return ctx
}

func clearHookEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"WX_SESSION_ID",
		"WX_SESSION_TOKEN",
		"WX_DAEMON_SOCKET",
		"WX_READINESS_TIMEOUT",
		"WX_RECOVERY_DISCARDED",
		"WX_WORKSPACE_ROOT",
		"WX_DIRECT_ROOT",
		"WX_DIRECT_OWNER_PID",
	} {
		t.Setenv(key, "")
	}
}

func TestHookLifecyclePayloadsAndReadinessGates(t *testing.T) {
	clearHookEnvironment(t)
	handler := &recordingHandler{}
	ctx := startHookServer(t, handler)
	t.Setenv("WX_SESSION_TOKEN", "token")
	t.Setenv("WX_READINESS_TIMEOUT", "2s")
	t.Setenv("WX_SESSION_ID", "wx-normal")
	if err := RunHook(ctx, "session-start", strings.NewReader(`{"session_id":"agent-normal","source":"startup","cwd":"/workspace"}`)); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"user-prompt-submit", "pre-tool-use"} {
		if err := RunHook(ctx, event, strings.NewReader("")); err != nil {
			t.Fatalf("%s: %v", event, err)
		}
	}
	if err := RunHook(ctx, "session-end", strings.NewReader(`{"session_id":"agent-normal"}`)); err != nil {
		t.Fatal(err)
	}

	wantMethods := "BindAgentSession,WaitReady,LeaseProgress,Release"
	if got := strings.Join(handler.methodsSnapshot(), ","); got != wantMethods {
		t.Fatalf("methods=%s, want %s", got, wantMethods)
	}
	if params := handler.paramsFor("BindAgentSession"); !strings.Contains(string(params), `"agent_session_id":"agent-normal"`) || !strings.Contains(string(params), `"source":"startup"`) {
		t.Fatalf("BindAgentSession params=%s", params)
	}
	if params := handler.paramsFor("WaitReady"); !strings.Contains(string(params), `"timeout_ms":2000`) {
		t.Fatalf("WaitReady params=%s", params)
	}
	if params := handler.paramsFor("Release"); !strings.Contains(string(params), `"reason":"session-end-hook"`) || !strings.Contains(string(params), `"agent_session_id":"agent-normal"`) {
		t.Fatalf("Release params=%s", params)
	}
}

func TestSessionStartHookAcceptsCompactionAfterStartup(t *testing.T) {
	clearHookEnvironment(t)
	handler := &recordingHandler{}
	ctx := startHookServer(t, handler)
	t.Setenv("WX_SESSION_ID", "wx-compact")
	t.Setenv("WX_SESSION_TOKEN", "token")

	for _, source := range []string{"startup", "compact"} {
		payload := `{"session_id":"agent-compact","source":"` + source + `"}`
		if err := RunHook(ctx, "session-start", strings.NewReader(payload)); err != nil {
			t.Fatalf("source=%s: %v", source, err)
		}
	}
	if methods := strings.Join(handler.methodsSnapshot(), ","); methods != "BindAgentSession,BindAgentSession" {
		t.Fatalf("methods=%s, want BindAgentSession,BindAgentSession", methods)
	}
}

func TestSessionEndHookUsesNewIdempotencyKeyForEachInvocation(t *testing.T) {
	clearHookEnvironment(t)
	handler := &recordingHandler{}
	ctx := startHookServer(t, handler)
	t.Setenv("WX_SESSION_ID", "wx-shared")
	t.Setenv("WX_SESSION_TOKEN", "token")

	for range 2 {
		if err := RunHook(ctx, "session-end", strings.NewReader(`{"session_id":"native-primary"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if methods := strings.Join(handler.methodsSnapshot(), ","); methods != "Release,Release" {
		t.Fatalf("methods=%s, want Release,Release", methods)
	}
}

func TestSessionStartHookSendsVerifiedCodexForkParent(t *testing.T) {
	clearHookEnvironment(t)
	handler := &recordingHandler{}
	ctx := startHookServer(t, handler)
	t.Setenv("WX_SESSION_TOKEN", "token")

	transcriptDir := t.TempDir()
	verifiedPath := filepath.Join(transcriptDir, "verified.jsonl")
	if err := os.WriteFile(verifiedPath, []byte(`{"type":"session_meta","payload":{"id":"codex-child","forked_from_id":"codex-parent"}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	mismatchPath := filepath.Join(transcriptDir, "mismatch.jsonl")
	if err := os.WriteFile(mismatchPath, []byte(`{"type":"session_meta","payload":{"id":"different","forked_from_id":"codex-parent"}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	noParentPath := filepath.Join(transcriptDir, "no-parent.jsonl")
	if err := os.WriteFile(noParentPath, []byte(`{"type":"session_meta","payload":{"id":"codex-child"}}
`), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, sessionID, transcriptPath, wantParent string
	}{
		{name: "verified", sessionID: "codex-child", transcriptPath: verifiedPath, wantParent: "codex-parent"},
		{name: "metadata mismatch", sessionID: "codex-mismatch", transcriptPath: mismatchPath},
		{name: "missing parent", sessionID: "codex-no-parent", transcriptPath: noParentPath},
		{name: "unreadable transcript", sessionID: "codex-unreadable", transcriptPath: filepath.Join(transcriptDir, "missing.jsonl")},
	}
	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]string{
				"session_id":      test.sessionID,
				"source":          "fork",
				"transcript_path": test.transcriptPath,
			})
			if err != nil {
				t.Fatal(err)
			}
			handler.mu.Lock()
			handler.methods = nil
			handler.params = nil
			handler.mu.Unlock()
			t.Setenv("WX_SESSION_ID", "wx-fork-"+string(rune('a'+index)))
			if err := RunHook(ctx, "session-start", strings.NewReader(string(payload))); err != nil {
				t.Fatal(err)
			}
			var got struct {
				ReplacesAgentSessionID string `json:"replaces_agent_session_id"`
			}
			if err := json.Unmarshal(handler.paramsFor("BindAgentSession"), &got); err != nil {
				t.Fatal(err)
			}
			if got.ReplacesAgentSessionID != test.wantParent {
				t.Fatalf("replacement parent=%q, want %q", got.ReplacesAgentSessionID, test.wantParent)
			}
		})
	}
}

func TestHookFailsClosedForMalformedEnvironmentAndPayload(t *testing.T) {
	clearHookEnvironment(t)
	if err := RunHook(context.Background(), "unknown", strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WX_SESSION_ID", "wx")
	if err := RunHook(context.Background(), "session-start", strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "incomplete wx hook environment") {
		t.Fatalf("incomplete environment error=%v", err)
	}
	t.Setenv("WX_SESSION_TOKEN", "token")
	t.Setenv("WX_DAEMON_SOCKET", testsupport.SocketPath(t, "missing.sock"))
	if err := RunHook(context.Background(), "session-start", strings.NewReader("{")); err == nil || !strings.Contains(err.Error(), "decode hook payload") {
		t.Fatalf("malformed payload error=%v", err)
	}
	if err := RunHook(context.Background(), "session-start", strings.NewReader(`{}`)); err == nil || !strings.Contains(err.Error(), "does not contain session_id") {
		t.Fatalf("missing session ID error=%v", err)
	}
	if err := RunHook(context.Background(), "session-end", strings.NewReader(`{}`)); err == nil || !strings.Contains(err.Error(), "does not contain session_id") {
		t.Fatalf("missing SessionEnd ID error=%v", err)
	}
	if err := RunHook(context.Background(), "session-start", failingHookReader{}); err == nil || !strings.Contains(err.Error(), "read fault") {
		t.Fatalf("input read error=%v", err)
	}
	if err := RunHook(context.Background(), "session-start", strings.NewReader(`{"session_id":"agent"}`)); err == nil {
		t.Fatal("binding through missing daemon socket succeeded")
	}
	if err := RunHook(context.Background(), "unknown", strings.NewReader("")); err == nil || !strings.Contains(err.Error(), `unknown hook event "unknown"`) {
		t.Fatalf("unknown event error=%v", err)
	}
	t.Setenv("WX_RECOVERY_DISCARDED", "true")
	if err := RunHook(context.Background(), "unknown", strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "invalid WX_RECOVERY_DISCARDED hook mode flag") {
		t.Fatalf("invalid recovery flag error=%v", err)
	}
}

func TestRecoveryDiscardedModeFlag(t *testing.T) {
	t.Setenv("WX_RECOVERY_DISCARDED", "")
	got, err := modeFlag("WX_RECOVERY_DISCARDED")
	if err != nil || got {
		t.Fatalf("empty recovery flag=(%v, %v)", got, err)
	}
	t.Setenv("WX_RECOVERY_DISCARDED", "1")
	got, err = modeFlag("WX_RECOVERY_DISCARDED")
	if err != nil || !got {
		t.Fatalf("enabled recovery flag=(%v, %v)", got, err)
	}
}

func TestRecordedClaudeAndCodexHookPayloads(t *testing.T) {
	clearHookEnvironment(t)
	handler := &recordingHandler{}
	ctx := startHookServer(t, handler)
	t.Setenv("WX_SESSION_TOKEN", "token")
	t.Setenv("WX_READINESS_TIMEOUT", "2s")

	tests := []struct {
		name, fixture, event, method string
	}{
		{name: "claude startup", fixture: "claude-2.1.258-session-start-startup.json", event: "session-start", method: "BindAgentSession"},
		{name: "claude resume", fixture: "claude-2.1.258-session-start-resume.json", event: "session-start", method: "BindAgentSession"},
		{name: "claude prompt", fixture: "claude-2.1.258-user-prompt-submit.json", event: "user-prompt-submit", method: "WaitReady"},
		{name: "claude tool", fixture: "claude-2.1.258-pre-tool-use.json", event: "pre-tool-use", method: "LeaseProgress"},
		{name: "claude end", fixture: "claude-2.1.258-session-end.json", event: "session-end", method: "Release"},
		{name: "codex resume", fixture: "codex-0.151.0-session-start-resume.json", event: "session-start", method: "BindAgentSession"},
		{name: "codex exec", fixture: "codex-0.151.0-pre-tool-use-exec.json", event: "pre-tool-use", method: "LeaseProgress"},
	}
	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", test.fixture))
			if err != nil {
				t.Fatal(err)
			}
			var recorded map[string]any
			if err := json.Unmarshal(data, &recorded); err != nil {
				t.Fatalf("invalid recorded payload: %v", err)
			}
			if recorded["hook_event_name"] == "" || recorded["session_id"] == "" {
				t.Fatalf("recorded payload lacks lifecycle identity: %s", data)
			}
			if test.fixture == "codex-0.151.0-pre-tool-use-exec.json" {
				if _, exists := recorded["workdir"]; exists {
					t.Fatal("Codex 0.151.0 fixture unexpectedly exposes exec workdir")
				}
				if recorded["cwd"] != "/tmp/wx-session/root" {
					t.Fatalf("Codex exec fixture cwd=%v", recorded["cwd"])
				}
			}
			handler.mu.Lock()
			handler.methods = nil
			handler.params = nil
			handler.mu.Unlock()
			t.Setenv("WX_SESSION_ID", "wx-recorded-"+string(rune('a'+index)))
			if err := RunHook(ctx, test.event, strings.NewReader(string(data))); err != nil {
				t.Fatal(err)
			}
			methods := handler.methodsSnapshot()
			if len(methods) != 1 || methods[0] != test.method {
				t.Fatalf("recorded payload routed to %v, want [%s]", methods, test.method)
			}
			if test.event == "session-start" {
				params := handler.paramsFor("BindAgentSession")
				if !strings.Contains(string(params), `"source":"`+recorded["source"].(string)+`"`) {
					t.Fatalf("source was not forwarded: %s", params)
				}
			}
		})
	}
}

// daemon を必要としない deny は readiness を待たずに出し、daemon に届かない場合も失わない。
func TestManagedPreToolUseDeniesWithoutReachingTheDaemon(t *testing.T) {
	clearHookEnvironment(t)
	t.Setenv("WX_SESSION_ID", "wx")
	t.Setenv("WX_SESSION_TOKEN", "token")
	t.Setenv("WX_DAEMON_SOCKET", testsupport.SocketPath(t, "missing.sock"))
	payload := `{"tool_name":"Agent","tool_input":{"prompt":"p","isolation":"worktree"}}`
	output := captureHookStdout(t, func() {
		if err := RunHook(context.Background(), "pre-tool-use", strings.NewReader(payload)); err != nil {
			t.Fatalf("deny was not emitted before readiness: %v", err)
		}
	})
	var decoded preToolUseHookOutput
	if err := json.Unmarshal([]byte(output), &decoded); err != nil || decoded.HookSpecificOutput.PermissionDecision != "deny" {
		t.Fatalf("stdout %q is not a single deny: %v", output, err)
	}
	// deny でなければ readiness を確かめ、daemon に届かなければ失敗する。
	if err := RunHook(context.Background(), "pre-tool-use", strings.NewReader(`{"tool_name":"Agent","tool_input":{"isolation":"remote"}}`)); err == nil {
		t.Fatal("pre-tool-use without a deny succeeded through a missing daemon socket")
	}
}

func TestHookRejectsInvalidReadinessTimeouts(t *testing.T) {
	clearHookEnvironment(t)
	t.Setenv("WX_SESSION_ID", "wx")
	t.Setenv("WX_SESSION_TOKEN", "token")
	t.Setenv("WX_DAEMON_SOCKET", testsupport.SocketPath(t, "missing.sock"))
	for _, timeout := range []string{"not-a-duration", "0s", "-1s"} {
		t.Run("invalid readiness timeout "+timeout, func(t *testing.T) {
			t.Setenv("WX_READINESS_TIMEOUT", timeout)
			err := RunHook(context.Background(), "user-prompt-submit", strings.NewReader(""))
			if err == nil || !strings.Contains(err.Error(), "invalid WX_READINESS_TIMEOUT") {
				t.Fatalf("invalid readiness timeout %q was accepted: %v", timeout, err)
			}
		})
	}
}

func TestReadinessHookSurvivesADaemonThatIsStillRestarting(t *testing.T) {
	clearHookEnvironment(t)
	socket := testsupport.SocketPath(t, "wxd.sock")
	handler := &recordingHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := &rpc.Server{Socket: socket, Handler: handler}
	done := make(chan error, 1)
	go func() {
		// hook 開始時は未待受で、kickstart -k から置換 process の最初の accept までの隙間に当たる。
		time.Sleep(200 * time.Millisecond)
		done <- server.Serve(ctx)
	}()
	t.Setenv("WX_DAEMON_SOCKET", socket)
	t.Setenv("WX_SESSION_TOKEN", "token")
	t.Setenv("WX_SESSION_ID", "wx-restarting")
	t.Setenv("WX_READINESS_TIMEOUT", "5s")
	if err := RunHook(ctx, "pre-tool-use", strings.NewReader("")); err != nil {
		t.Fatalf("pre-tool-use hook failed across a daemon restart: %v", err)
	}
	methods := strings.Join(handler.methodsSnapshot(), ",")
	if !strings.Contains(methods, "LeaseProgress") {
		t.Fatalf("methods=%s, want LeaseProgress", methods)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// wx -n の直接起動には session が無い。daemon へ一切接続せず、pre-tool-use の判定だけを出す。
func TestDirectHookDecidesWithoutContactingTheDaemon(t *testing.T) {
	clearHookEnvironment(t)
	handler := &recordingHandler{}
	ctx := startHookServer(t, handler)
	t.Setenv("WX_DIRECT_ROOT", "/tmp/wx-direct/root")
	for name, test := range map[string]struct {
		cwd    string
		decide bool
	}{
		"root":         {cwd: "/tmp/wx-direct/root", decide: true},
		"subdirectory": {cwd: "/tmp/wx-direct/root/repo/pkg", decide: true},
		"sibling":      {cwd: "/tmp/wx-direct/root-other", decide: false},
	} {
		t.Run(name, func(t *testing.T) {
			payload := `{"cwd":"` + test.cwd + `","tool_input":{"command":"git worktree add ../x"}}`
			output := captureHookStdout(t, func() {
				if err := RunHook(ctx, "pre-tool-use", strings.NewReader(payload)); err != nil {
					t.Fatal(err)
				}
			})
			if methods := handler.methodsSnapshot(); len(methods) != 0 {
				t.Fatalf("methods=%v, want no RPC at all", methods)
			}
			if !test.decide {
				if output != "" {
					t.Fatalf("a command outside the direct root emitted %q", output)
				}
				return
			}
			var decoded preToolUseHookOutput
			if err := json.Unmarshal([]byte(output), &decoded); err != nil {
				t.Fatalf("stdout %q is not a single JSON object: %v", output, err)
			}
			if decoded.HookSpecificOutput.PermissionDecision != "allow" {
				t.Fatalf("permissionDecision=%q, want allow", decoded.HookSpecificOutput.PermissionDecision)
			}
			if got := string(decoded.HookSpecificOutput.UpdatedInput["command"]); got != `"wx new --link ../x --start-point HEAD"` {
				t.Fatalf("rewritten command=%s, want wx new --link", got)
			}
		})
	}
}

// 直接起動の判定は pre-tool-use だけで、他の event は出力もエラーも出さない。
// 管理下 session の環境が揃っているときは従来の daemon 経路を優先する。
func TestDirectHookIsLimitedToPreToolUseAndYieldsToManagedSessions(t *testing.T) {
	for _, event := range []string{"session-start", "user-prompt-submit", "session-end"} {
		t.Run("direct "+event, func(t *testing.T) {
			clearHookEnvironment(t)
			handler := &recordingHandler{}
			ctx := startHookServer(t, handler)
			t.Setenv("WX_DIRECT_ROOT", "/tmp/wx-direct/root")
			output := captureHookStdout(t, func() {
				if err := RunHook(ctx, event, strings.NewReader(`{"session_id":"agent","source":"startup"}`)); err != nil {
					t.Fatalf("%s: %v", event, err)
				}
			})
			if output != "" || len(handler.methodsSnapshot()) != 0 {
				t.Fatalf("%s emitted %q and methods %v", event, output, handler.methodsSnapshot())
			}
		})
	}
	t.Run("managed session wins", func(t *testing.T) {
		clearHookEnvironment(t)
		handler := &recordingHandler{}
		ctx := startHookServer(t, handler)
		t.Setenv("WX_SESSION_ID", "wx-managed")
		t.Setenv("WX_SESSION_TOKEN", "token")
		t.Setenv("WX_READINESS_TIMEOUT", "2s")
		t.Setenv("WX_WORKSPACE_ROOT", "/tmp/wx-session/root")
		// direct の境界だけが一致しても、管理下 session の workspace 外なので書き換えない。
		t.Setenv("WX_DIRECT_ROOT", "/tmp/wx-direct/root")
		payload := `{"cwd":"/tmp/wx-direct/root","tool_input":{"command":"git worktree add ../x"}}`
		output := captureHookStdout(t, func() {
			if err := RunHook(ctx, "pre-tool-use", strings.NewReader(payload)); err != nil {
				t.Fatal(err)
			}
		})
		if methods := handler.methodsSnapshot(); len(methods) != 1 || methods[0] != "LeaseProgress" {
			t.Fatalf("methods=%v, want [LeaseProgress]", methods)
		}
		if output != "" {
			t.Fatalf("direct root decided inside a managed session: %q", output)
		}
	})
	// WX_SESSION_ID だけが残った壊れた環境は、direct の変数があっても fail-closed のままにする。
	t.Run("incomplete managed environment", func(t *testing.T) {
		clearHookEnvironment(t)
		t.Setenv("WX_SESSION_ID", "wx-broken")
		t.Setenv("WX_DIRECT_ROOT", "/tmp/wx-direct/root")
		if err := RunHook(context.Background(), "pre-tool-use", strings.NewReader("")); err == nil {
			t.Fatal("an incomplete wx hook environment was accepted")
		}
	})
}
