package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/config"
	"github.com/HappyOnigiri/WorktreeX/internal/daemon"
	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/rpc"
	"github.com/HappyOnigiri/WorktreeX/internal/testsupport"
)

type launcherHandler struct {
	mu           sync.Mutex
	methods      []string
	lease        daemon.Lease
	agentPID     int
	failRegister bool
	// leaseParams は最初の ResolveAndLease の Params を保持する。貸出コマンドが載せる種別と親を検査する。
	leaseParams json.RawMessage
	// leaseParamsAll は ResolveAndLease の Params を要求順に保持する。設定を振る測定が回ごとに送る値を検査する。
	leaseParamsAll []json.RawMessage
	// slots は Slots の応答を差し替える点である。nil なら失敗を返し、使用量を引けない daemon として扱われる。
	slots []daemon.SlotView
	// releaseLeaseReply と resumeStatus は貸出コマンドの test が応答を差し替える点である。nil なら既定の応答を返す。
	releaseLeaseReply    map[string]any
	releaseStatusReplies []map[string]any
	releaseStatusErr     error
	releaseStatusCalls   int
	resumeStatus         map[string]any
	// leaseErr は ResolveAndLease を失敗させる点である。nil なら既定の貸出を返す。
	leaseErr error
	// waitReadyErr は準備待ちを失敗させる点である。nil なら成功を返す。
	waitReadyErr error
	// waitReadyHook は準備待ちを止める点である。nil なら即座に成功を返す。
	waitReadyHook func(context.Context) error
	// confirmLinkErr は symlink の確認を失敗させる点である。nil なら成功を返す。
	confirmLinkErr error
	// releaseReasons は Release 要求の reason を順に保持する。中断時の返却理由を検査する。
	releaseReasons []string
	// prepareTimings は PrepareTimings の応答を差し替える点である。nil なら既定の応答を返し、内訳なしとして扱われる。
	prepareTimings map[string]any
	// leaseProgress は LeaseProgress の応答を差し替える点である。nil なら実行中の区間なしとして扱われる。
	leaseProgress map[string]any
	// setupOnboarding は貸出前の初回検査問い合わせへの応答である。zero value は記録済みとして扱う。
	setupOnboarding    daemon.SetupOnboarding
	setupOnboardingErr error
}

func (h *launcherHandler) Handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	h.mu.Lock()
	h.methods = append(h.methods, method)
	if method == "Release" {
		var params struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(raw, &params) == nil {
			h.releaseReasons = append(h.releaseReasons, params.Reason)
		}
	}
	if method == "ResolveAndLease" {
		if h.leaseParams == nil {
			h.leaseParams = append(json.RawMessage(nil), raw...)
		}
		h.leaseParamsAll = append(h.leaseParamsAll, append(json.RawMessage(nil), raw...))
	}
	if method == "RegisterAgentProcess" {
		var params struct {
			AgentPID int `json:"agent_pid"`
		}
		if json.Unmarshal(raw, &params) == nil {
			h.agentPID = params.AgentPID
		}
	}
	leaseErr := h.leaseErr
	h.mu.Unlock()
	if method == "ResolveAndLease" && leaseErr != nil {
		return nil, leaseErr
	}
	if method == "RegisterAgentProcess" && h.failRegister {
		return nil, errors.New("injected registration failure")
	}
	switch method {
	case "ResolveSetupOnboarding":
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.setupOnboardingErr != nil {
			return nil, h.setupOnboardingErr
		}
		return h.setupOnboarding, nil
	case "ResolveAndLease", "Resume", "AllocateResumeSlot":
		return h.lease, nil
	case "WaitReady":
		h.mu.Lock()
		waitReadyErr, waitReadyHook := h.waitReadyErr, h.waitReadyHook
		h.mu.Unlock()
		if waitReadyErr != nil {
			return nil, waitReadyErr
		}
		if waitReadyHook != nil {
			return nil, waitReadyHook(ctx)
		}
		return map[string]bool{"ok": true}, nil
	case "ConfirmLeaseLink":
		h.mu.Lock()
		defer h.mu.Unlock()
		return map[string]bool{"ok": true}, h.confirmLinkErr
	case "LeaseProgress":
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.leaseProgress != nil {
			return h.leaseProgress, nil
		}
		return map[string]any{"state": "PREPARING"}, nil
	case "ResumeStatus":
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.resumeStatus != nil {
			return h.resumeStatus, nil
		}
		return map[string]bool{"expired": false}, nil
	case "ReleaseLease":
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.releaseLeaseReply != nil {
			return h.releaseLeaseReply, nil
		}
		return map[string]any{"released": true, "discarded": false}, nil
	case "ReleaseStatus":
		h.mu.Lock()
		h.releaseStatusCalls++
		call := h.releaseStatusCalls
		statusErr := h.releaseStatusErr
		replies := h.releaseStatusReplies
		h.mu.Unlock()
		if statusErr != nil {
			return nil, statusErr
		}
		if len(replies) > 0 {
			if call > len(replies) {
				call = len(replies)
			}
			return replies[call-1], nil
		}
		return map[string]any{"state": "SUCCEEDED"}, nil
	case "Slots":
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.slots == nil {
			// 使用量を差し替えていない test で測定を待たせないため、引けない daemon として即座に失敗を返す。
			return nil, errors.New("slot usage is not available in this test")
		}
		return h.slots, nil
	case "PrepareTimings":
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.prepareTimings != nil {
			return h.prepareTimings, nil
		}
		return map[string]any{"measurements": []any{}}, nil
	default:
		return map[string]bool{"ok": true}, nil
	}
}

func TestRunAgentFailsClosedWhenAgentRegistrationFails(t *testing.T) {
	temp, err := os.MkdirTemp("/tmp", "wx-cli-register-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(temp) })
	socket := filepath.Join(temp, "wxd.sock")
	workspace := filepath.Join(temp, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	handler := &launcherHandler{lease: daemon.Lease{SessionID: "session", Token: "token", Path: workspace, Ready: true}, failRegister: true}
	ctx, cancel := context.WithCancel(context.Background())
	server := &rpc.Server{Socket: socket, Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	waitForSocket(t, socket, done)
	agentScript := filepath.Join(temp, "agent")
	if err := os.WriteFile(agentScript, []byte("#!/bin/sh\nexec </dev/null >/dev/null 2>&1\nwhile kill -0 \"$1\" 2>/dev/null; do sleep 0.05; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	client := Client{RPC: rpc.Client{Socket: socket, Timeout: time.Second}, Config: config.Defaults()}
	if exit := client.runAgent(ctx, agentScript, []string{strconv.Itoa(os.Getpid())}, nil, false, ""); exit != 1 {
		t.Fatalf("RunAgent exit=%d", exit)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunAgentHelperProcess(t *testing.T) {
	if os.Getenv("WX_RUN_AGENT_HELPER") != "1" {
		return
	}
	client := Client{RPC: rpc.Client{Socket: os.Getenv("WX_HELPER_SOCKET"), Timeout: time.Second}, Config: config.Defaults()}
	os.Exit(client.runAgent(context.Background(), os.Getenv("WX_HELPER_AGENT"), []string{os.Getenv("WX_HELPER_PID_FILE"), os.Getenv("WX_HELPER_GUARDIAN_PID")}, nil, false, ""))
}

func TestSupervisorKillLeavesRegisteredAgentProtected(t *testing.T) {
	temp, err := os.MkdirTemp("/tmp", "wx-cli-kill-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(temp) })
	socket := filepath.Join(temp, "wxd.sock")
	workspace := filepath.Join(temp, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	handler := &launcherHandler{lease: daemon.Lease{SessionID: "session", Token: "token", Path: workspace, SourceWorkspace: temp, Ready: true}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server := &rpc.Server{Socket: socket, Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	waitForSocket(t, socket, done)
	agentScript := filepath.Join(temp, "agent")
	pidFile := filepath.Join(temp, "agent.pid")
	if err := os.WriteFile(agentScript, []byte("#!/bin/sh\nexec </dev/null >/dev/null 2>&1\nprintf '%s' $$ > \"$1\"\nwhile kill -0 \"$2\" 2>/dev/null; do sleep 0.05; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	supervisor := exec.Command(os.Args[0], "-test.run=^TestRunAgentHelperProcess$")
	supervisor.Env = append(os.Environ(), "WX_RUN_AGENT_HELPER=1", "WX_HELPER_SOCKET="+socket, "WX_HELPER_AGENT="+agentScript, "WX_HELPER_PID_FILE="+pidFile, "WX_HELPER_GUARDIAN_PID="+strconv.Itoa(os.Getpid()))
	if err := supervisor.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if supervisor.Process != nil {
			_ = supervisor.Process.Kill()
		}
		_ = supervisor.Wait()
	})
	waitForPathWithin(t, pidFile, 10*time.Second)
	var agentPID int
	// coverage と race の実行中は machine が飽和し、agent が registration RPC より先に起動し得る。
	// 他の process-level test と同じ上限で registration を待つ。
	waitUntilCLI(t, 10*time.Second, func() bool {
		handler.mu.Lock()
		defer handler.mu.Unlock()
		agentPID = handler.agentPID
		return agentPID > 0
	})
	if err := supervisor.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Wait(); err == nil {
		t.Fatal("killed supervisor exited successfully")
	}
	supervisor.Process = nil
	if err := syscall.Kill(agentPID, 0); err != nil {
		t.Fatalf("registered agent did not survive supervisor kill: %v", err)
	}
	if err := syscall.Kill(agentPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// waitForSocket は socket が接続を受け付けるまで待ち、先に Serve が終わったらその原因を報告する。
func waitForSocket(t *testing.T, socket string, serve chan error) {
	t.Helper()
	testsupport.WaitForSocket(t, socket, serve)
}

func waitForPathWithin(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	waitUntilCLI(t, timeout, func() bool {
		_, err := os.Lstat(path)
		return err == nil
	})
}

func waitUntilCLI(t *testing.T, timeout time.Duration, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !predicate() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not become true")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestChildEnvironmentScrubsInheritedWXInvocationState(t *testing.T) {
	base := []string{
		"PATH=/bin",
		"WX_SESSION_ID=parent",
		"WX_SESSION_TOKEN=parent-token",
		"WX_RECOVERY_DISCARDED=1",
		"WX_DIRECT_ROOT=/parent/root",
		"WX_DIRECT_OWNER_PID=4242",
		"KEEP=present",
	}
	child := childEnvironment(base, []string{"WX_SESSION_ID=child", "WX_SESSION_TOKEN=child-token"})
	values := make(map[string]string)
	for _, entry := range child {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			if _, exists := values[key]; exists {
				t.Fatalf("environment contains duplicate key %q: %v", key, child)
			}
			values[key] = value
		}
	}
	if values["WX_SESSION_ID"] != "child" || values["WX_SESSION_TOKEN"] != "child-token" || values["KEEP"] != "present" {
		t.Fatalf("current child environment was not applied: %v", values)
	}
	// wx -n の中から通常 session を起動したとき、direct 判定の変数を持ち込ませない。
	for _, key := range []string{"WX_RECOVERY_DISCARDED", envDirectRoot, envDirectOwnerPID} {
		if _, exists := values[key]; exists {
			t.Fatalf("parent invocation mode %s leaked into child: %v", key, values)
		}
	}
}

func TestRunAgentUsesForegroundReadyFallbackWhenHooksAreUnavailable(t *testing.T) {
	temp, err := os.MkdirTemp("/tmp", "wx-cli-fallback-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(temp) })
	t.Setenv("HOME", filepath.Join(temp, "home"))
	for _, key := range []string{"WX_RECOVERY_DISCARDED"} {
		t.Setenv(key, "1")
	}
	socket := filepath.Join(temp, "wxd.sock")
	workspace := filepath.Join(temp, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	handler := &launcherHandler{lease: daemon.Lease{SessionID: "fallback-session", Token: "fallback-token", Path: workspace, Ready: false}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server := &rpc.Server{Socket: socket, Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	waitForSocket(t, socket, done)
	agentScript := filepath.Join(temp, "agent")
	if err := os.WriteFile(agentScript, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	client := Client{RPC: rpc.Client{Socket: socket, Timeout: time.Second}, Config: config.Defaults()}
	stderr := captureStderrForLease(t, func() {
		if exit := client.runAgent(ctx, agentScript, nil, nil, false, ""); exit != 0 {
			t.Fatalf("RunAgent exit=%d", exit)
		}
	})
	if !strings.Contains(stderr, "wx setup") {
		t.Fatalf("stderr=%q, want guidance to configure readiness hooks", stderr)
	}
	handler.mu.Lock()
	methods := append([]string(nil), handler.methods...)
	handler.mu.Unlock()
	waitIndex, registerIndex := -1, -1
	for index, method := range methods {
		if method == "WaitReady" {
			waitIndex = index
		}
		if method == "RegisterAgentProcess" {
			registerIndex = index
		}
	}
	if waitIndex < 0 || registerIndex < 0 || waitIndex > registerIndex {
		t.Fatalf("unavailable hooks did not gate child startup: methods=%v", methods)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunAgentSupervisesChildAndReleasesLease(t *testing.T) {
	temp, err := os.MkdirTemp("/tmp", "wx-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(temp) })
	socket := filepath.Join(temp, "wxd.sock")
	workspace := filepath.Join(temp, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	handler := &launcherHandler{lease: daemon.Lease{SessionID: "session", Token: "token", Path: workspace, SourceWorkspace: temp, Ready: true}}
	ctx, cancel := context.WithCancel(context.Background())
	server := &rpc.Server{Socket: socket, Handler: handler}
	done := make(chan error, 1)
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("RPC server: %v", err)
		}
	})
	go func() { done <- server.Serve(ctx) }()
	waitForSocket(t, socket, done)
	script := filepath.Join(temp, "agent")
	result := filepath.Join(temp, "result")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n%s\\n%s\\n%s\\n' \"$PWD\" \"$WX_SESSION_ID\" \"$$\" \"$(ps -o pgid= -p $$)\" > \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	client := Client{RPC: rpc.Client{Socket: socket, Timeout: time.Second}, Config: config.Defaults()}
	if exit := client.runAgent(ctx, script, []string{result}, nil, false, ""); exit != 0 {
		t.Fatalf("RunAgent exit=%d", exit)
	}
	data, err := os.ReadFile(result)
	canonicalWorkspace, _ := filepath.EvalSymlinks(workspace)
	fields := strings.Fields(string(data))
	if err != nil || len(fields) != 4 || fields[0] != canonicalWorkspace || fields[1] != "session" {
		t.Fatalf("child environment=%q err=%v", data, err)
	}
	pid, pidErr := strconv.Atoi(fields[2])
	pgid, pgidErr := strconv.Atoi(fields[3])
	if pidErr != nil || pgidErr != nil || pgid != pid || pgid == syscall.Getpgrp() {
		t.Fatalf("child process group: pid=%d pgid=%d parent_pgid=%d pid_err=%v pgid_err=%v", pid, pgid, syscall.Getpgrp(), pidErr, pgidErr)
	}
	handler.mu.Lock()
	methods := append([]string(nil), handler.methods...)
	handler.mu.Unlock()
	for _, required := range []string{"Ping", "ResolveAndLease", "RegisterAgentProcess", "Release"} {
		found := false
		for _, method := range methods {
			found = found || method == required
		}
		if !found {
			t.Fatalf("methods=%v missing %s", methods, required)
		}
	}
}

// NEW-1: lease directory を開いた後に設定済み root を置換しても、agent CWD は置換先 directory を指してはならない。
func TestRunAgentKeepsDescriptorBoundCWDAcrossRootReplacement(t *testing.T) {
	base, err := os.MkdirTemp("", "wx-cwd-")
	if err != nil {
		t.Fatal(err)
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	root := filepath.Join(base, "worktrees")
	workspace := filepath.Join(root, "workspace")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(outside, "workspace"), 0o700); err != nil {
		t.Fatal(err)
	}
	directory, identity, err := domain.OpenOwnedDirectory(root, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := directory.Close(); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(base, "wxd.sock")
	handler := &launcherHandler{lease: daemon.Lease{SessionID: "session", Token: "token", Path: workspace, RootIdentity: identity, Ready: true}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server := &rpc.Server{Socket: socket, Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	waitForSocket(t, socket, done)
	agent := filepath.Join(base, "agent")
	result := filepath.Join(base, "agent-pwd")
	if err := os.WriteFile(agent, []byte("#!/bin/sh\npwd -P > \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	oldRoot := root + "-old"
	cfg := config.Defaults()
	cfg.System.Storage.WorktreeRoot = root
	client := Client{
		RPC:    rpc.Client{Socket: socket, Timeout: time.Second},
		Config: cfg,
		beforeAgentStart: func() {
			if err := os.Rename(root, oldRoot); err != nil {
				t.Fatalf("replace configured root: %v", err)
			}
			if err := os.Symlink(outside, root); err != nil {
				t.Fatalf("install replacement root: %v", err)
			}
		},
	}
	if exit := client.runAgent(ctx, agent, []string{result}, nil, false, ""); exit != 0 {
		t.Fatalf("RunAgent exit=%d", exit)
	}
	data, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(oldRoot, "workspace"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != want {
		t.Fatalf("agent CWD=%q want pinned %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(outside, "workspace", "agent-pwd")); !os.IsNotExist(err) {
		t.Fatalf("replacement directory received agent output: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
