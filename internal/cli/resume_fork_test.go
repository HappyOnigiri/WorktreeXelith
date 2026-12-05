package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HappyOnigiri/WorktreeX/internal/daemon"
	"github.com/HappyOnigiri/WorktreeX/internal/rpc"
)

func TestResumeForkLaunchesAgentAfterFullReady(t *testing.T) {
	for _, tc := range []struct {
		name, agent, explicit string
		args                  []string
		want                  func(path string) string
	}{
		{"wx ID", "claude", "original", []string{"--resume", "ignored", "--fork-session", "--model", "sonnet", "prompt"}, func(string) string {
			return "--resume native-original --fork-session --model sonnet prompt"
		}},
		{"Claude native ID", "claude", "", []string{"--resume", "native-original", "--model", "sonnet", "prompt"}, func(string) string {
			return "--resume native-original --fork-session --model sonnet prompt"
		}},
		{"Codex native ID", "codex", "", []string{"resume", "-C", "/ignored", "native-original", "--model", "o3", "prompt"}, func(path string) string {
			return "--no-daemon fork --cd " + path + " native-original --model o3 prompt"
		}},
		{"Codex exec native ID", "codex", "", []string{"exec", "--json", "resume", "native-original", "-o", "answer.txt", "prompt"}, func(path string) string {
			return "--no-daemon exec --cd " + path + " --json fork native-original -o answer.txt prompt"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, client, record := setupForkLaunch(t, tc.agent)
			var exit int
			stderr := captureStderrForLease(t, func() {
				exit = client.runAgent(context.Background(), tc.agent, tc.args, nil, false, tc.explicit)
			})
			if exit != 0 || !strings.Contains(stderr, handler.lease.Path) {
				t.Fatalf("fork exit=%d stderr=%s", exit, stderr)
			}
			if events := readEventLog(t, handler.eventLog); !eventsBefore(events, "rpc:WaitReady", "agent") {
				t.Fatalf("fork did not wait for full readiness: %v", events)
			}
			launch := readLaunchRecord(t, record)
			if launch["args"] != tc.want(handler.lease.Path) || launch["WX_FORK_SOURCE_ID"] != "native-original" || launch["WX_RECOVERY_DISCARDED"] != "" {
				t.Fatalf("fork argv or environment: %v", launch)
			}
			var request rpc.ForkLeaseParams
			if err := json.Unmarshal(handler.paramsFor("ForkLease"), &request); err != nil {
				t.Fatal(err)
			}
			if request.WXSessionID != "original" || request.AgentSessionID != "native-original" || request.Agent != tc.agent || request.ClientPID != os.Getpid() {
				t.Fatalf("fork request=%+v", request)
			}
		})
	}
}

func TestResumeForkReturnsOnlyTheNewLeaseOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		forkErr          error
		prepareErr       error
		failAgent        bool
		wantRelease      bool
	}{
		{name: "old daemon", forkErr: errors.New(rpc.UnknownMethodMessage), diagnostic: "update and restart"},
		{name: "unbound source", forkErr: errors.New("no native session ID yet"), diagnostic: "no native session ID yet"},
		{name: "preparation", prepareErr: errors.New("injected prepare failure"), diagnostic: "injected prepare failure", wantRelease: true},
		{name: "agent", failAgent: true, diagnostic: "exited with status 9", wantRelease: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, client, record := setupForkLaunch(t, "claude")
			if tc.forkErr != nil {
				handler.leaseErrors = map[string][]error{"ForkLease": {tc.forkErr}}
			}
			if tc.prepareErr != nil {
				handler.waitReadyErrors = []error{tc.prepareErr}
			}
			if tc.failAgent {
				path := filepath.Join(t.TempDir(), "claude")
				if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 9\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				prependPath(t, filepath.Dir(path))
			}
			stderr := captureStderrForLease(t, func() {
				if exit := client.RunResume(context.Background(), "original", "claude", nil, nil, false); exit == 0 {
					t.Fatal("fork succeeded despite the injected failure")
				}
			})
			if !strings.Contains(stderr, tc.diagnostic) || len(handler.historyFor("Resume")) != 0 {
				t.Fatalf("unexpected fallback or diagnostic: methods=%v stderr=%s", handler.methodsSnapshot(), stderr)
			}
			releases := handler.historyFor("Release")
			if tc.wantRelease {
				if len(releases) != 1 || !strings.Contains(string(releases[0]), `"session_id":"new-fork"`) {
					t.Fatalf("release must target the new lease once: %s", releases)
				}
			} else if len(releases) != 0 {
				t.Fatalf("release without a fork lease: %s", releases)
			}
			if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected normal agent launch: %v", err)
			}
		})
	}
}

func TestResumeForkRechecksReleaseAndNativeID(t *testing.T) {
	for _, tc := range []struct {
		name, state, nativeID string
		wantRestore           bool
	}{
		{"saving", "SNAPSHOTTING", "native-original", true},
		{"archived", "ARCHIVED", "native-original", true},
		{"changed", "ARCHIVED", "native-changed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, client, record := setupForkLaunch(t, "codex")
			handler.forkReleased = true
			handler.nextStatus = &resumeStatus{WXSessionID: "original", Agent: "codex", AgentSessionID: tc.nativeID, State: tc.state}
			exit := client.RunResume(context.Background(), "original", "codex", nil, nil, false)
			if (exit == 0) != tc.wantRestore || len(handler.historyFor("ResumeStatus")) != 2 {
				t.Fatalf("exit=%d methods=%v", exit, handler.methodsSnapshot())
			}
			if tc.wantRestore {
				if launch := readLaunchRecord(t, record); !strings.Contains(launch["args"], " resume ") || launch["WX_FORK_SOURCE_ID"] != "" {
					t.Fatalf("fallback did not launch normal resume: %v", launch)
				}
			} else if len(handler.historyFor("Resume")) != 0 {
				t.Fatalf("resume used a changed native ID: %v", handler.methodsSnapshot())
			}
		})
	}
}

func setupForkLaunch(t *testing.T, agent string) (*resumeLaunchHandler, Client, string) {
	t.Helper()
	home := isolatedResumeHome(t)
	installReadinessHooks(t, home, agent)
	record := filepath.Join(t.TempDir(), "launch-record")
	eventLog := filepath.Join(t.TempDir(), "events")
	t.Setenv("WX_TEST_LAUNCH_RECORD", record)
	t.Setenv("WX_TEST_EVENT_RECORD", eventLog)
	t.Setenv("WX_FORK_SOURCE_ID", "inherited-fork")
	prependPath(t, filepath.Dir(writeLaunchRecorder(t, agent)))
	handler := &resumeLaunchHandler{
		lease:    daemon.Lease{SessionID: "new-fork", Token: "new-token", Path: t.TempDir()},
		status:   resumeStatus{WXSessionID: "original", Agent: agent, AgentSessionID: "native-original", State: "ACTIVE"},
		eventLog: eventLog,
	}
	client, stop := serveResumeLaunchRPC(t, handler)
	t.Cleanup(stop)
	return handler, client, record
}
