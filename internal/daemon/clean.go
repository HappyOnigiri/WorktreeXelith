package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

// cleanTerminationGrace は --all が使用中の session へ与える猶予である。
// 期限までに停止を確認できない対象は失敗として閉じ、強制終了はしない。
const cleanTerminationGrace = 30 * time.Second

// cleanBoundaryWait は準備・保存・削除途中の対象を安全な処理境界まで待つ上限である。
// 進行が止まった対象を無期限に待つと、clean 実行中は新規貸出を断るため workspace 全体が使えなくなる。
const cleanBoundaryWait = 5 * time.Minute

// cleanPollInterval は clean の進行監視の間隔である。既存ジョブの完了を監視するだけで worker は占有しない。
const cleanPollInterval = 200 * time.Millisecond

// cleanTargetState は clean_targets.state の値。遷移は Store の compare-and-swap で検証する。
const (
	cleanTargetPending     = "PENDING"
	cleanTargetTerminating = "TERMINATING"
	cleanTargetSaving      = "SAVING"
	cleanTargetRemoving    = "REMOVING"
	cleanTargetDone        = "DONE"
	cleanTargetFailed      = "FAILED"
	cleanTargetSkipped     = "SKIPPED"
	cleanTargetQuarantined = "QUARANTINED"
)

// sessionInUse は session が使用中かを返す。SNAPSHOTTED slot は owner を保持したまま終了済みなので、
// slot に owner が付いていることだけを使用中の根拠にしない。
func sessionInUse(sessionState string) bool {
	switch sessionState {
	case "STARTING", "ACTIVE", "RESTORING", "UNBOUND":
		return true
	default:
		return false
	}
}

// standbySlot は次の session を待つ待機用 slot（ホットスタンバイ）かを返す。補充途中の PREPARING も含める。
// owner が付いた slot は貸出済みで、世代遅れの STALE は再利用されない残骸なので、どちらも待機用としては扱わない。
func standbySlot(candidate state.CleanCandidate) bool {
	return candidate.SessionID == "" && (candidate.SlotState == "READY" || candidate.SlotState == "PREPARING")
}

// cleanMode は run へ永続化する mode を返す。--all は待機用 worktree の削除も含むため、その組み合わせは独立した mode にしない。
func cleanMode(all, standby bool) string {
	switch {
	case all:
		return "all"
	case standby:
		return "standby"
	default:
		return "normal"
	}
}

// planCleanTargets は受付時点の候補から対象と除外理由を確定する。
// 通常の clean は使用中の session と待機用 slot を対象外とし、--standby は待機用を、--all は加えて起動・復元途中も含める。
// 隔離 slot は retention.quarantined の残りを問わず全 mode で削除対象にする。削除範囲は DB の登録で決める。
// 未保全の submodule 作業を持つ slot は discard 無しでは残す。clear の契約は「作業は先に保存する」だが、この作業は保存できないためである。
// workspaceID が空でなければその workspace の slot だけを対象にし、範囲外は SKIPPED ではなく target を作らずに落とす。
// SKIPPED にすると利用者が指定していない workspace の slot が結果に並び、件数も指定した範囲を表さなくなる。
// 帰属が確定していない slot（workspace_id が空）は、範囲指定の命令では巻き込まない。
// commentlint:allow-long -- mode ごとの対象範囲と、保存できない作業や範囲外の候補を残す理由を 1 か所に残す
func planCleanTargets(candidates []state.CleanCandidate, workspaceID string, all, standby, discard bool) []state.CleanTarget {
	out := make([]state.CleanTarget, 0, len(candidates))
	for _, candidate := range candidates {
		if workspaceID != "" && candidate.WorkspaceID != workspaceID {
			continue
		}
		target := state.CleanTarget{
			SlotID: candidate.SlotID, WorkspaceID: candidate.WorkspaceID,
			SessionID: candidate.SessionID, Path: candidate.Path, State: cleanTargetPending,
			AcceptedQuarantined: candidate.SlotState == "QUARANTINED",
		}
		switch {
		case !discard && candidate.UnsavedSubmodules > 0:
			target.State, target.Reason = cleanTargetSkipped, unsavedSubmoduleSkipReason(candidate.UnsavedSubmodules)
		case standbySlot(candidate):
			if !all && !standby {
				target.State, target.Reason = cleanTargetSkipped, "standby worktree is not in use; rerun with --standby to delete it"
			}
		case !sessionInUse(candidate.SessionState):
			// 終了済み・無効化された未使用 slot はそのまま削除経路へ進む。
		case !all:
			target.State, target.Reason = cleanTargetSkipped, skipReasonInUse(candidate)
		default:
			if reason := unsavedDataRisk(candidate); reason != "" {
				target.State, target.Reason = cleanTargetSkipped, reason
			}
		}
		out = append(out, target)
	}
	return out
}

// skipReasonInUse は --all 無しで使用中の slot を残すときの理由を返す。
// wx new の貸出は停止させる相手がいないため、--all ではなく wx release を案内する。
func skipReasonInUse(candidate state.CleanCandidate) string {
	if candidate.LeaseKind == state.LeaseKindPath {
		return "session " + candidate.SessionID + " holds a lease from wx new; run wx release " + candidate.SessionID + " to return it"
	}
	return "session " + candidate.SessionID + " is in use; rerun with --all to ask it to stop"
}

// unsavedSubmoduleSkipReason は、snapshot に入らなかった submodule 作業のために残す slot の理由を返す。
func unsavedSubmoduleSkipReason(unsaved int) string {
	return fmt.Sprintf("%d submodule(s) hold work wx could not snapshot; run wx doctor for the details, or rerun with --discard to delete it anyway", unsaved)
}

// unsavedDataRisk は、使用中の slot を停止後に削除してよいと証明できない理由を返す。証明できる場合は空文字を返す。
func unsavedDataRisk(candidate state.CleanCandidate) string {
	switch candidate.SessionState {
	case "UNBOUND":
		// workspace 未確定の resume slot は bind 前で worktree を持たない。repository 行があれば証明が崩れている。
		if candidate.Repositories != 0 {
			return "unbound slot already has repositories; wx cannot prove it holds no unsaved work"
		}
		return ""
	case "RESTORING":
		// 復元途中の内容は復元元 session の snapshot が持つ。snapshot が無ければ復元可能な形式が残らない。
		if candidate.ParentSnapshots == 0 {
			return "restoring slot has no recovery snapshot to fall back on"
		}
		return ""
	default:
		return ""
	}
}

// cleanWorkspaces は補充を停止すべき workspace を、実際に削除へ進む対象から集める。
// 待機用 worktree を残すモードでは停止しない。残すと決めた以上、補充で数が戻ることは矛盾しないためである。
func cleanWorkspaces(targets []state.CleanTarget, removeStandby bool) []string {
	if !removeStandby {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, target := range targets {
		if target.State != cleanTargetPending || target.WorkspaceID == "" || seen[target.WorkspaceID] {
			continue
		}
		seen[target.WorkspaceID] = true
		out = append(out, target.WorkspaceID)
	}
	return out
}

// cleanSummary は対象一覧を状態別に集計する。CLI の表示と終了コードの根拠になる。
func cleanSummary(targets []state.CleanTarget) map[string]int {
	summary := map[string]int{"total": len(targets)}
	for _, key := range []string{cleanTargetPending, cleanTargetTerminating, cleanTargetSaving, cleanTargetRemoving, cleanTargetDone, cleanTargetFailed, cleanTargetSkipped, cleanTargetQuarantined} {
		summary[key] = 0
	}
	for _, target := range targets {
		summary[target.State]++
	}
	return summary
}

func cleanReply(run state.CleanRun, targets []state.CleanTarget, dryRun bool) map[string]any {
	reply := map[string]any{
		"run_id": run.ID, "mode": run.Mode, "state": run.State,
		"dry_run": dryRun, "targets": targets, "summary": cleanSummary(targets),
		"replenish_pending": run.Replenish && run.ReplenishState != state.CleanReplenishDone,
	}
	if run.ReplenishResult != "" {
		reply["replenish"] = json.RawMessage(run.ReplenishResult)
	}
	return reply
}

// CleanRequest は `wx clear` 1 回分の指示である。Path が空なら全 workspace を対象にする。
type CleanRequest struct {
	Path      string
	All       bool
	Standby   bool
	Discard   bool
	DryRun    bool
	Replenish bool
}

// Clean は保持期限を待たずに wx 管理下の worktree を削除する。
// dry-run は終了要求・補充停止・ジョブ登録・隔離を含め一切状態を変更せず、調査時点の見込みだけを返す。
// Path は dry-run でも先に検証する。打ち間違えた path で「対象なし」とだけ返すと、消えていないことに気付けないためである。
func (m *Manager) Clean(ctx context.Context, request CleanRequest) (map[string]any, error) {
	workspaceID, err := m.cleanScope(ctx, request.Path)
	if err != nil {
		return nil, err
	}
	candidates, err := m.store.CleanCandidates(ctx)
	if err != nil {
		return nil, err
	}
	mode := cleanMode(request.All, request.Standby)
	if request.Discard {
		mode += "-discard"
	}
	targets := planCleanTargets(candidates, workspaceID, request.All, request.Standby, request.Discard)
	if request.DryRun {
		return cleanReply(state.CleanRun{Mode: mode, State: "DRY_RUN"}, targets, true), nil
	}
	id, err := domain.NewShortID()
	if err != nil {
		return nil, err
	}
	accepted := state.CleanRun{ID: id, Mode: mode, WorkspaceID: workspaceID, Replenish: request.Replenish}
	runID, joined, err := m.store.BeginCleanRun(ctx, accepted, targets, cleanWorkspaces(targets, request.All || request.Standby))
	if err != nil {
		return nil, err
	}
	if joined {
		m.log.Info("joined the clean already in progress", "run_id", runID, "mode", mode, "workspace_id", workspaceID)
	}
	m.startCleanDriver(runID)
	run, stored, err := m.store.CleanRunByID(ctx, runID)
	if err != nil {
		return nil, err
	}
	return cleanReply(run, stored, false), nil
}

// cleanScope は path 指定を workspace ID へ解決する。path が空なら全 workspace を表す空文字を返す。
func (m *Manager) cleanScope(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	canonical, err := domain.Canonicalize(path)
	if err != nil {
		return "", err
	}
	w, err := m.store.WorkspaceByRoot(ctx, string(canonical))
	if err != nil {
		return "", fmt.Errorf("%s is not a registered workspace: %w", canonical, err)
	}
	return string(w.ID), nil
}

// CleanStatus は run 1 件の現在の進捗を返す。CLI は短い RPC の繰り返しで完了まで待つ。
func (m *Manager) CleanStatus(ctx context.Context, runID string) (map[string]any, error) {
	run, targets, err := m.store.CleanRunByID(ctx, runID)
	if err != nil {
		return nil, err
	}
	return cleanReply(run, targets, false), nil
}

// resumeCleanRuns は daemon 再起動後に、受付済みの run を同じ対象と期限で再開する。
// 補充再開だけが残った run は driver では拾えないので、閉じた run の掃き出しを別に行う。
// 再開の途中で落ちた claim もここで引き受け直す。
func (m *Manager) resumeCleanRuns(ctx context.Context) {
	runs, err := m.store.RunningCleanRuns(ctx)
	if err != nil {
		m.log.Error("resume clean runs failed", "error", err)
		return
	}
	for _, run := range runs {
		m.startCleanDriver(run.ID)
	}
	pending, err := m.store.PendingCleanReplenishRuns(ctx)
	if err != nil {
		m.log.Error("list pending clean replenishments failed", "error", err)
		return
	}
	for _, run := range pending {
		m.runCleanReplenish(ctx, run.ID, true)
	}
}

// startCleanDriver は run ごとに 1 つだけ進行管理を走らせる。同じ run への再実行は既存の driver に合流する。
func (m *Manager) startCleanDriver(runID string) {
	m.mu.Lock()
	if m.cleanDrivers == nil {
		m.cleanDrivers = map[string]bool{}
	}
	if m.cleanDrivers[runID] {
		m.mu.Unlock()
		return
	}
	m.cleanDrivers[runID] = true
	m.mu.Unlock()
	started := m.startBackground(func() {
		defer func() {
			m.mu.Lock()
			delete(m.cleanDrivers, runID)
			m.mu.Unlock()
		}()
		m.driveClean(runID)
	})
	if !started {
		m.mu.Lock()
		delete(m.cleanDrivers, runID)
		m.mu.Unlock()
	}
}

func (m *Manager) driveClean(runID string) {
	waiting := map[string]time.Time{}
	ticker := time.NewTicker(cleanPollInterval)
	defer ticker.Stop()
	for {
		done, err := m.advanceClean(m.ctx, runID, waiting)
		if err != nil && m.ctx.Err() == nil {
			m.log.Error("clean progress failed", "run_id", runID, "error", err)
		}
		if done {
			m.log.Info("clean finished", "run_id", runID)
			// 補充再開は run が閉じた後にしか置けない。RUNNING の間は assertNoActiveClean が停止解除を断るためである。
			m.runCleanReplenish(m.ctx, runID, false)
			// 削除分は forgetSlotUsage が引き、保存で増えた snapshot は各返却の測定が足すので、ここでは root 全体を歩かない。
			// 隔離で残った実体のように slot 単位で追えない分は、次の周期 walk で合わせる。
			return
		}
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// advanceClean は各対象を 1 段だけ進め、run 全体が閉じたかを返す。
func (m *Manager) advanceClean(ctx context.Context, runID string, waiting map[string]time.Time) (bool, error) {
	run, targets, err := m.store.CleanRunByID(ctx, runID)
	if err != nil {
		return false, err
	}
	if run.State != state.CleanRunRunning {
		return true, nil
	}
	for _, target := range targets {
		switch target.State {
		case cleanTargetDone, cleanTargetFailed, cleanTargetSkipped, cleanTargetQuarantined:
			continue
		case cleanTargetTerminating:
			m.advanceTerminating(ctx, run, target)
		case cleanTargetRemoving:
			m.advanceRemoving(ctx, run, target)
		default:
			m.advancePending(ctx, run, target, waiting)
		}
	}
	return m.store.FinishCleanRun(ctx, runID)
}

// sessionStateOf は slot を占有する session の状態を返す。session が無ければ空文字を返す。
func (m *Manager) sessionStateOf(ctx context.Context, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	session, err := m.store.SessionByID(ctx, sessionID)
	if err != nil {
		return ""
	}
	return session.State
}

// detachedLease は、agent 以外の貸出で生きた client も agent も持たない session かを返す。
// 該当する貸出は終了要求を受け取る相手がいないため、clean はその場で返却する。
func (m *Manager) detachedLease(ctx context.Context, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	session, err := m.store.SessionByID(ctx, sessionID)
	if err != nil || session.LeaseKind == "" || session.LeaseKind == state.LeaseKindAgent {
		return false
	}
	return !processAlive(session.ClientPID) && !processAlive(session.AgentPID)
}

// advancePending は使用中なら終了要求へ、未使用なら削除ジョブへ進める。
// 準備・保存・削除途中の対象は既存ジョブと競合せず、安全な処理境界まで待つ。
func (m *Manager) advancePending(ctx context.Context, run state.CleanRun, target state.CleanTarget, waiting map[string]time.Time) {
	slot, err := m.store.Slot(ctx, target.SlotID)
	if err != nil {
		m.failCleanTarget(ctx, run.ID, target, "slot record is unreadable: "+err.Error())
		return
	}
	if m.skipNewlyProtectedTarget(ctx, run, target, slot.State) {
		return
	}
	if slot.OwnerSessionID != "" && slot.OwnerSessionID != target.SessionID {
		m.moveCleanTarget(ctx, run.ID, target, cleanTargetSkipped, "workspace owner changed after clear selected this slot")
		return
	}
	sessionState := m.sessionStateOf(ctx, target.SessionID)
	switch {
	case slot.State == "ARCHIVED":
		m.moveCleanTarget(ctx, run.ID, target, cleanTargetDone, "")
		return
	case sessionInUse(sessionState):
		// 生きた client も agent も持たない貸出（wx new）は終了要求の宛先が無い。
		// 要求を積んでも誰も応答しないので、その場で返却して保存経路へ進める。
		if m.detachedLease(ctx, target.SessionID) {
			candidate := state.OrphanCandidate{ID: target.SessionID, WorkspaceID: target.WorkspaceID, SlotID: target.SlotID}
			// 返却が書き込めていない target を保存待ちへ進めると、保存を待つ相手がいないまま止まる。
			// この巡回では進めず、次の巡回で返却からやり直す。
			_, scheduled, err := m.releaseLeaseDiscarding(ctx, candidate, "clean-release", strings.HasSuffix(run.Mode, "-discard"))
			if err != nil {
				m.log.Error("lease release failed", "session_id", target.SessionID, "error", err)
				return
			}
			// --discard は返却と同じ transaction で削除を積めるので、保存の完了を待たず削除待ちへ進める。
			if scheduled {
				m.moveCleanTarget(ctx, run.ID, target, cleanTargetRemoving, "")
				return
			}
			m.moveCleanTarget(ctx, run.ID, target, cleanTargetSaving, "")
			return
		}
		if strings.TrimSuffix(run.Mode, "-discard") != "all" {
			m.moveCleanTarget(ctx, run.ID, target, cleanTargetSkipped, "session "+target.SessionID+" is in use")
			return
		}
		requestID, idErr := domain.NewID()
		if idErr != nil {
			return
		}
		if err := m.store.RequestSessionTermination(ctx, run.ID, target.SlotID, target.SessionID, requestID, time.Now().Add(cleanTerminationGrace)); err != nil {
			m.log.Debug("request session termination deferred", "run_id", run.ID, "slot_id", target.SlotID, "error", err)
		}
		return
	case slot.State == "REMOVING":
		// 既存の削除ジョブが動いているので、重複登録せず完了だけを監視する。
		m.moveCleanTarget(ctx, run.ID, target, cleanTargetRemoving, "")
		return
	case strings.HasSuffix(run.Mode, "-discard"):
		job, changed, err := m.reserveRemoval(ctx, slot.ID, "", true)
		if err != nil {
			m.failCleanTarget(ctx, run.ID, target, err.Error())
			return
		}
		if changed {
			m.schedule(job)
			m.moveCleanTarget(ctx, run.ID, target, cleanTargetRemoving, "")
			return
		}
	case slot.State == "SNAPSHOTTED" && slot.FailureCode == state.RetainedWorktreeChanged:
		m.moveCleanTarget(ctx, run.ID, target, cleanTargetSkipped, "retained worktree changed after snapshot; use --discard to delete it")
		return
	case slot.State == "READY" || slot.State == "STALE" || slot.State == "SNAPSHOTTED":
		if m.scheduleRemovalCandidate(ctx, slot.ID, slot.Path, target.SessionID, "clean removal scheduling failed").Scheduled == 1 {
			m.moveCleanTarget(ctx, run.ID, target, cleanTargetRemoving, "")
			return
		}
	case slot.State == "FAILED":
		job, changed, scheduleErr := m.store.ScheduleFailedSlotRemoval(ctx, slot.ID)
		if scheduleErr != nil {
			m.log.Error("clean failed-slot removal scheduling failed", "slot_id", slot.ID, "error", scheduleErr)
			return
		}
		if changed {
			m.schedule(job)
			m.moveCleanTarget(ctx, run.ID, target, cleanTargetRemoving, "")
			return
		}
	case slot.State == "QUARANTINED" && target.SessionID != "" && !target.AcceptedQuarantined:
		// 受付後の隔離は、この clear が待っていた保存の失敗を含む。保存してから消す契約なので、作業を残して閉じる。
		m.moveCleanTarget(ctx, run.ID, target, cleanTargetQuarantined, "slot was quarantined while clear was running, so its work may not be saved; copy what you need, then rerun wx clear to delete it")
		return
	case slot.State == "QUARANTINED":
		pid, pidErr := m.slotAgentProcess(ctx, slot.ID)
		if pidErr != nil {
			m.failCleanTarget(ctx, run.ID, target, "agent process records are unreadable: "+pidErr.Error())
			return
		}
		// agent の終了は待っても保証されないので、境界待ちに落とさず閉じる。
		if pid != 0 {
			m.moveCleanTarget(ctx, run.ID, target, cleanTargetQuarantined, fmt.Sprintf("agent process %d is still using the quarantined slot", pid))
			return
		}
		// GC と同じ予約経路へ流し、retention の残りだけを飛ばす。
		job, changed, scheduleErr := m.store.ScheduleQuarantinedRemoval(ctx, slot.ID)
		if scheduleErr != nil {
			m.log.Error("clean quarantined-slot removal scheduling failed", "slot_id", slot.ID, "error", scheduleErr)
			return
		}
		if changed {
			m.schedule(job)
			m.moveCleanTarget(ctx, run.ID, target, cleanTargetRemoving, "")
			return
		}
	}
	m.waitForBoundary(ctx, run.ID, target, waiting, slot.State)
}

// skipNewlyProtectedTarget は、run の受付後に未保全 submodule 作業が判明した対象を残し、閉じたかを返す。
// 受付時点の候補は終了確認前の件数なので、同じ run の snapshot が追加した保護はここで初めて見える。
// --discard は利用者が破棄を明示した実行なので再判定しない。記録が読めないときも削除へ進めず失敗として閉じる。
func (m *Manager) skipNewlyProtectedTarget(ctx context.Context, run state.CleanRun, target state.CleanTarget, slotState string) bool {
	if strings.HasSuffix(run.Mode, "-discard") || slotState == "ARCHIVED" {
		return false
	}
	unsaved, err := m.store.UnsavedSubmoduleCount(ctx, target.SlotID)
	if err != nil {
		m.failCleanTarget(ctx, run.ID, target, "unsaved submodule records are unreadable: "+err.Error())
		return true
	}
	if unsaved == 0 {
		return false
	}
	m.moveCleanTarget(ctx, run.ID, target, cleanTargetSkipped, unsavedSubmoduleSkipReason(unsaved))
	return true
}

// waitForBoundary は進行中の対象を待ち、上限を超えたら失敗として閉じる。
func (m *Manager) waitForBoundary(ctx context.Context, runID string, target state.CleanTarget, waiting map[string]time.Time, slotState string) {
	since, seen := waiting[target.SlotID]
	if !seen {
		waiting[target.SlotID] = m.currentTime()
		return
	}
	if m.sinceNow(since) < cleanBoundaryWait {
		return
	}
	m.failCleanTarget(ctx, runID, target, fmt.Sprintf("slot stayed in %s for more than %s", slotState, cleanBoundaryWait))
}

// advanceTerminating は停止の確認と期限切れを判定する。応答しない旧 client も、自然終了を確認できれば保存経路へ進む。
func (m *Manager) advanceTerminating(ctx context.Context, run state.CleanRun, target state.CleanTarget) {
	if !sessionInUse(m.sessionStateOf(ctx, target.SessionID)) {
		m.closePendingTermination(ctx, target.SessionID, "CONFIRMED")
		m.moveCleanTarget(ctx, run.ID, target, cleanTargetSaving, "")
		return
	}
	deadline, err := time.Parse(time.RFC3339Nano, target.TerminateDeadline)
	if err != nil || time.Now().Before(deadline) {
		return
	}
	// 期限切れ後に遅れて終了しても、この要求では即時削除せず通常の返却処理に戻す。
	m.closePendingTermination(ctx, target.SessionID, "TIMED_OUT")
	m.failCleanTarget(ctx, run.ID, target, fmt.Sprintf("session %s did not stop within %s", target.SessionID, cleanTerminationGrace))
}

// closePendingTermination は未応答の終了要求を、記録された要求 ID のまま閉じる。
func (m *Manager) closePendingTermination(ctx context.Context, sessionID, to string) {
	request, found, err := m.store.PendingTermination(ctx, sessionID)
	if err != nil || !found {
		return
	}
	if err := m.store.FinishTermination(ctx, sessionID, request.RequestID, to); err != nil {
		m.log.Debug("close termination request failed", "session_id", sessionID, "to", to, "error", err)
	}
}

// advanceRemoving は削除ジョブの結果を判定する。隔離された対象は実体を残したまま失敗として閉じる。
func (m *Manager) advanceRemoving(ctx context.Context, run state.CleanRun, target state.CleanTarget) {
	// 利用者が clear の完了を待つ削除なので、保守枠 1 本の順番待ちに置かず利用者向けの枠へ回す。
	// 分類は run と target の現在の状態から毎回決め直し、この昇格を job へ永続化しない。
	if m.jobQueue.promote(target.SlotID) {
		m.log.Debug("clean removal was promoted to the interactive class", "run_id", run.ID, "slot_id", target.SlotID)
	}
	slot, err := m.store.Slot(ctx, target.SlotID)
	if err != nil {
		m.failCleanTarget(ctx, run.ID, target, "slot record is unreadable: "+err.Error())
		return
	}
	switch slot.State {
	case "ARCHIVED":
		m.moveCleanTarget(ctx, run.ID, target, cleanTargetDone, "")
	case "SNAPSHOTTED":
		m.failCleanTarget(ctx, run.ID, target, "removal failed; retry clear or use --discard to skip saving")
	case "QUARANTINED":
		m.moveCleanTarget(ctx, run.ID, target, cleanTargetQuarantined, "removal failed; registered artifact remains eligible for retry")
	}
}

func (m *Manager) moveCleanTarget(ctx context.Context, runID string, target state.CleanTarget, to, reason string) {
	from := []string{cleanTargetPending, cleanTargetTerminating, cleanTargetSaving, cleanTargetRemoving}
	if err := m.store.SetCleanTargetState(ctx, runID, target.SlotID, from, to, reason); err != nil {
		m.log.Debug("clean target transition skipped", "run_id", runID, "slot_id", target.SlotID, "to", to, "error", err)
	}
}

func (m *Manager) failCleanTarget(ctx context.Context, runID string, target state.CleanTarget, reason string) {
	m.moveCleanTarget(ctx, runID, target, cleanTargetFailed, reason)
}

// ConfirmTermination は client からの停止確認を受け取り、通常の返却経路へ進める。
// daemon は記録された PID へ signal を送らず、停止したことは session token を持つ client の応答だけを根拠にする。
func (m *Manager) ConfirmTermination(ctx context.Context, id, token, requestID string) error {
	if _, err := m.store.Session(ctx, id, token); err != nil {
		return err
	}
	if err := m.store.FinishTermination(ctx, id, requestID, "CONFIRMED"); err != nil {
		return err
	}
	return m.Release(ctx, id, token, "clean-terminate")
}

// terminationReply は heartbeat と agent 登録の応答へ、有効な終了要求を載せる。
// 起動と要求が競合しても、登録応答で受け取った client が起動直後のプロセスを終了させられる。
func (m *Manager) terminationReply(ctx context.Context, sessionID string, base map[string]any) map[string]any {
	request, found, err := m.store.PendingTermination(ctx, sessionID)
	if err != nil || !found {
		return base
	}
	base["terminate"] = map[string]any{"request_id": request.RequestID, "deadline": request.Deadline}
	return base
}

// replenishSuspended は workspace の待機用 worktree 補充が停止中かを返す。
// 読み取りに失敗したときは補充を止める側へ倒し、clean 直後の再生成を避ける。
func (m *Manager) replenishSuspended(ctx context.Context, workspaceID string) bool {
	if workspaceID == "" {
		return false
	}
	suspended, err := m.store.ReplenishSuspended(ctx, workspaceID)
	if err != nil {
		m.log.Error("read replenish suspension failed", "workspace_id", workspaceID, "error", err)
		return true
	}
	return suspended
}

// resumeReplenish は手動起動（貸出・resume）が成功した workspace の補充を再開する。
// clean 由来か standby の準備失敗かで区別しない。停止理由が何であれ、成功が環境の回復を示すためである。
// `wx clear --replenish` の再開はこの経路ではなく、補充の予約まで行う RetryStandby を通す。
func (m *Manager) resumeReplenish(ctx context.Context, workspaceID string) {
	if workspaceID == "" {
		return
	}
	if err := m.store.ResumeReplenish(ctx, workspaceID); err != nil {
		m.log.Error("resume standby replenishment failed", "workspace_id", workspaceID, "error", err)
		return
	}
	m.clearStandbySuspensionWarned(workspaceID)
}

// suspendStandbyReplenishment は待機用 slot の準備が失敗した workspace の自動補充を止める。
// 隔離実体を GC が消すようになったため、この停止が無いと削除と補充が交互に繰り返される。
// session に紐づく準備（cold start・復元）は手動起動そのものなので対象にしない。
func (m *Manager) suspendStandbyReplenishment(ctx context.Context, job state.Job) {
	suspended, err := m.store.SuspendFailedStandbyReplenishment(ctx, job.ID)
	if err != nil {
		m.log.Error("suspend standby replenishment failed", "workspace_id", job.WorkspaceID, "job_id", job.ID, "error", err)
		return
	}
	if suspended && m.markStandbySuspensionWarned(job.WorkspaceID) {
		m.log.Warn("standby replenishment stopped after a preparation failure", "workspace_id", job.WorkspaceID, "job_id", job.ID)
	}
}

// IsCleanConflict は clean 実行中に断られた要求かを返す。CLI はこの区別で再実行を案内する。
func IsCleanConflict(err error) bool {
	return errors.Is(err, state.ErrCleanInProgress) || errors.Is(err, state.ErrCleanModeConflict)
}
