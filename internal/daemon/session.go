package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

func (m *Manager) Heartbeat(ctx context.Context, id, token string) error {
	return m.store.Heartbeat(ctx, id, token)
}

func (m *Manager) RegisterAgentProcess(ctx context.Context, id, token string, pid int) error {
	return m.store.RegisterAgentProcess(ctx, id, token, pid)
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// processStartTime は pid のプロセス開始時刻を返す。取得できない場合は ok=false を返す。
// 実体はプラットフォーム別ファイルにあり、テストでは差し替える。
var processStartTime = osProcessStartTime

// agentProcessActiveAt は、返却済み session の agent_pid が今もそのエージェントのものかを返す。
// OS は終了したプロセスの PID を別プロセスへ再利用するため、kill(pid,0) の成否だけでは区別できない。
// 開始が released_at より後のプロセスは、返却前に動いていたエージェントではないので生存扱いにしない。
// 開始時刻を取れない場合と released_at が空・不正な場合は、worktree を誤って消さないよう生存扱いのままにする。
// commentlint:allow-long -- PID 再利用の判定根拠と、迷う場合に生存側へ倒す理由を残す
func agentProcessActiveAt(pid int, releasedAt string) bool {
	if !processAlive(pid) {
		return false
	}
	released, err := state.ParseTime(releasedAt)
	if err != nil {
		return true
	}
	started, ok := processStartTime(pid)
	if !ok {
		return true
	}
	return !started.After(released)
}

// ReleaseUnreceivedPathLease は、まだ path を渡せていない path 貸出を返却する。
// wx new の待機が中断されると client は token ごと消えるが、path 貸出は client_pid も heartbeat も持たず
// OrphanCandidates から外れるため、ここで返さないと次の契機まで slot を占める。path 以外は対象にしない。
// wx -n の lease_owner_pid による回収も、その起動元は path を受け取る前から生きているので間に合わない。
// commentlint:allow-long -- 他の回収経路では間に合わない理由を残す
func (m *Manager) ReleaseUnreceivedPathLease(ctx context.Context, id, token string) {
	session, err := m.store.Session(ctx, id, token)
	if err != nil {
		m.log.Warn("could not inspect a lease after its client disconnected", "session_id", id, "error", err)
		return
	}
	if session.LeaseKind != state.LeaseKindPath || !sessionInUse(session.State) {
		return
	}
	m.log.Info("releasing a path lease whose client disconnected before the workspace was ready", "session_id", id, "slot_id", session.SlotID)
	if err := m.Release(ctx, id, token, "lease-setup-failed"); err != nil {
		m.log.Error("lease release failed", "session_id", id, "error", err)
	}
}

func (m *Manager) WaitReady(ctx context.Context, id, token string) error {
	return m.waitReadiness(ctx, id, token, false)
}

// ClaimPrepareFailureNotice は、準備に失敗したまま貸出を続けている session へ渡す案内を 1 回だけ返す。
// 案内が無い場合は空文字を返す。hook の stdout はエージェントの context に入るため、
// 本文は原因へ自力で辿れる材料（止まった区間・失敗 code・詳細ログ）に絞り、1 行に収める。
func (m *Manager) ClaimPrepareFailureNotice(ctx context.Context, id, token string) (string, error) {
	if _, err := m.store.Session(ctx, id, token); err != nil {
		return "", err
	}
	notice, ok, err := m.store.ClaimPrepareFailureNotice(ctx, id)
	if err != nil || !ok {
		return "", err
	}
	phase, detailPath := notice.Phase, notice.DetailPath
	if phase == "" {
		phase = "unknown"
	}
	if detailPath == "" {
		detailPath = "unavailable"
	}
	oneLine := strings.NewReplacer("\n", " ", "\r", " ")
	return oneLine.Replace(fmt.Sprintf("wx prepare notice: this workspace is incomplete because preparation failed after the agent had already started. phase=%s failure_code=%s detail_path=%s. Files may be missing and prepare commands may not have run; work saved here is still snapshotted when the session ends.", phase, notice.Code, detailPath)), nil
}

// WaitEarlyReady は起動用ファイルまでの準備を待ち、hook が使う WaitReady とは独立に判定する。
func (m *Manager) WaitEarlyReady(ctx context.Context, id, token string) error {
	return m.waitReadiness(ctx, id, token, true)
}

// LeaseProgress は貸出の準備がいまどこにいるかである。表示専用で、準備の結果には関与しない。
type LeaseProgress struct {
	// State は slot の状態。
	State string `json:"state"`
	// Running は準備 job がこの slot で走っていることを示す。
	// Phase は区間の切れ目でも空になるため、job 待ち行列との区別はこちらで行う。
	Running bool `json:"running,omitempty"`
	// Phase は実行中の準備区間名。`wx bench` の区間名と同じ語彙である。
	Phase string `json:"phase,omitempty"`
	// Target は Phase が属する repository の、workspace root からの相対 path である。
	// 区間名は repository ごとに繰り返すため、これが無いと表示が何周目かを読めない。
	// workspace 全体に属する区間と単一 repository の workspace では空になる。
	Target string `json:"target,omitempty"`
	// TargetIndex は TargetTotal 件中の何件目かで、1 始まりである。対象を持たない区間では 0 になる。
	TargetIndex int `json:"target_index,omitempty"`
	TargetTotal int `json:"target_total,omitempty"`
	// PhaseElapsedMS は Phase が始まってからの経過である。
	PhaseElapsedMS int64 `json:"phase_elapsed_ms,omitempty"`
}

// LeaseProgress は準備中の slot の現在位置を返す。認証は WaitReady と同じく session ID と token で行う。
// 再貸出で slot を引き継いだ後も、現在の owner だけが準備を読める。
func (m *Manager) LeaseProgress(ctx context.Context, id, token string) (LeaseProgress, error) {
	session, err := m.store.Session(ctx, id, token)
	if err != nil {
		return LeaseProgress{}, err
	}
	slot, err := m.store.Slot(ctx, session.SlotID)
	if err != nil {
		return LeaseProgress{}, err
	}
	if slot.OwnerSessionID != session.ID {
		return LeaseProgress{}, errors.New("session no longer owns its workspace")
	}
	active, running, ok := m.ActivePhase(session.SlotID)
	progress := LeaseProgress{State: slot.State, Running: running}
	if ok {
		progress.Phase = active.Name
		progress.Target = active.Scope.Target
		progress.TargetIndex, progress.TargetTotal = active.Scope.Index, active.Scope.Total
		progress.PhaseElapsedMS = time.Since(active.Start).Milliseconds()
	}
	return progress, nil
}

func (m *Manager) waitReadiness(ctx context.Context, id, token string, early bool) error {
	session, err := m.store.Session(ctx, id, token)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		slot, err := m.store.Slot(ctx, session.SlotID)
		if err != nil {
			return err
		}
		if slot.OwnerSessionID != session.ID {
			return errors.New("session no longer owns its workspace")
		}
		switch slot.State {
		case "READY", "LEASED":
			if !early {
				return nil
			}
		case "FAILED", "QUARANTINED":
			failureID := slot.FailureCode
			if failureID == "" {
				failureID = "UNKNOWN"
			}
			for _, prefix := range []string{"PREPARE_FAILED:", "RESTORE_FAILED:"} {
				if strings.HasPrefix(failureID, prefix) {
					failureID = strings.TrimPrefix(failureID, prefix)
					break
				}
			}
			metadata := readPrepareDiagnostic(slot.FailureDetailPath)
			if metadata.FailureID != "" {
				failureID = metadata.FailureID
			}
			detailPath := slot.FailureDetailPath
			if detailPath == "" {
				detailPath = "unavailable"
			}
			exitCode := "unknown"
			if metadata.HasExitCode {
				exitCode = strconv.Itoa(metadata.ExitCode)
			}
			// 復元の失敗は marker で区別する。client は会話の再開を優先し、新しい worktree で作り直してよいか確認する。
			// 待機枠の更新に固有の失敗も marker で区別し、client は確認を出さずに cold start で起動し直す。
			// 二つの集合は互いに素なので、marker は多くとも 1 つしか付かない。
			marker := ""
			switch {
			case recoveryUnavailable(slot.FailureCode):
				marker = " " + RecoveryUnavailableMarker
			case coldStartRetryable(slot.FailureCode):
				marker = " " + ColdStartRetryableMarker
			}
			return fmt.Errorf("workspace readiness failed: state=%s failure_id=%s%s detail_path=%s exit_code=%s timed_out=%t canceled=%t; run `wx status` or `wx doctor` for details", slot.State, failureID, marker, detailPath, exitCode, metadata.TimedOut, metadata.Canceled)
		}
		if early {
			session, sessionErr := m.store.Session(ctx, id, token)
			if sessionErr != nil {
				return sessionErr
			}
			switch session.State {
			case "STARTING", "ACTIVE":
			default:
				return fmt.Errorf("workspace readiness failed: session state=%s", session.State)
			}
			switch slot.State {
			case "READY", "LEASED":
				return nil
			case "PREPARING":
				if slot.EarlyReadyAt != "" {
					return nil
				}
			default:
				return fmt.Errorf("workspace readiness failed: state=%s", slot.State)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type prepareDiagnosticMetadata struct {
	FailureID   string
	ExitCode    int
	HasExitCode bool
	TimedOut    bool
	Canceled    bool
}

func readPrepareDiagnostic(path string) prepareDiagnosticMetadata {
	var metadata prepareDiagnosticMetadata
	if path == "" {
		return metadata
	}
	file, err := os.Open(path)
	if err != nil {
		return metadata
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 8<<10))
	if err != nil {
		return metadata
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		switch key {
		case "failure_id":
			metadata.FailureID = strings.TrimSpace(value)
		case "exit_code", "exit_status":
			if exitCode, parseErr := strconv.Atoi(strings.TrimSpace(value)); parseErr == nil {
				metadata.ExitCode, metadata.HasExitCode = exitCode, true
			}
		case "timed_out":
			metadata.TimedOut, _ = strconv.ParseBool(strings.TrimSpace(value))
		case "canceled":
			metadata.Canceled, _ = strconv.ParseBool(strings.TrimSpace(value))
		}
	}
	return metadata
}

func (m *Manager) BindAgentSession(ctx context.Context, id, token, agentID string, replaces ...string) error {
	if _, err := m.store.Session(ctx, id, token); err != nil {
		return err
	}
	return m.store.BindAgentSession(ctx, id, agentID, replaces...)
}

func (m *Manager) BindAgentSessionFromHook(ctx context.Context, id, token, agentID, source string, replaces ...string) (bool, error) {
	return m.bindAgentSessionFromHook(ctx, id, token, agentID, source, "", replaces...)
}

func (m *Manager) bindAgentSessionFromHook(ctx context.Context, id, token, agentID, source, forkSource string, replaces ...string) (bool, error) {
	if _, err := m.store.Session(ctx, id, token); err != nil {
		return false, err
	}
	primary, err := m.store.BindAgentSessionWithForkSource(ctx, id, agentID, source, forkSource, replaces...)
	if err == nil && !primary {
		m.log.Info("ignored an auxiliary Codex session start", "session_id", id, "agent_session_id", agentID, "source", source)
	}
	return primary, err
}
