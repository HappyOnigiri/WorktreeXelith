package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type GCCandidate struct{ SlotID, SessionID, Path, FailureCode string }

type StandbyGCCandidate struct{ SlotID, WorkspaceID, Path, State string }

// HotRepositoryIDs は hot_standby window、つまり hotBefore より後に lease された repository を返す。
// last_leased_at をまだ書いていない進行中の貸出も hot に含める。使用中の repository を cold と判定すると、補充が COLD の待機枠を作るためである。
// 一度も lease されておらず進行中の貸出も無い repository は、実際の lease 前に standby を先読み作成しないよう除外する。
func (s *Store) HotRepositoryIDs(ctx context.Context, hotBefore string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id FROM repositories r WHERE (r.last_leased_at IS NOT NULL AND r.last_leased_at>?) OR EXISTS (SELECT 1 FROM slot_repositories sr JOIN slots sl ON sl.id=sr.slot_id WHERE sr.repository_id=r.id AND sl.owner_session_id IS NOT NULL AND sl.state IN ('ALLOCATING','REGISTERING','PREPARING','RESTORING','LEASED'))`, hotBefore)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

type ColdRepositoryCandidate struct{ SlotID, WorkspaceID, RepositoryID, WorktreePath string }

func (s *Store) ColdRepositoryCandidates(ctx context.Context, hotBefore string) ([]ColdRepositoryCandidate, error) {
	return s.coldRepositoryCandidates(ctx, hotBefore, nil)
}

// ColdRepositoryCandidatesForWarm は workspace ごとの待機枠数が正の workspace だけを COLD 化候補にする。
// global が 0 でも個別設定が正なら、その workspace の保持期限処理を継続できる。
// floor は最短の保持期間から作った緩い cutoff で、hotBefore が workspace root ごとの正確な cutoff を返す。
func (s *Store) ColdRepositoryCandidatesForWarm(ctx context.Context, floor string, warm func(root string) int, hotBefore func(root string) string) ([]ColdRepositoryCandidate, error) {
	return s.coldRepositoryCandidates(ctx, floor, func(root string, lastLeasedAt string) bool {
		if warm(root) <= 0 {
			return false
		}
		// 一度も lease されていない repository は SQL の IS NULL 分岐と同じく常に cold 扱いにする。
		return lastLeasedAt == "" || lastLeasedAt <= hotBefore(root)
	})
}

func (s *Store) coldRepositoryCandidates(ctx context.Context, hotBefore string, include func(root, lastLeasedAt string) bool) ([]ColdRepositoryCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sl.id,sl.workspace_id,sr.repository_id,rt.path||'/'||sl.rel_path||'/'||sr.dir_name,COALESCE(w.root_path,''),COALESCE(r.last_leased_at,'') FROM slots sl JOIN roots rt ON rt.id=sl.root_id LEFT JOIN workspaces w ON w.id=sl.workspace_id JOIN slot_repositories sr ON sr.slot_id=sl.id JOIN repositories r ON r.id=sr.repository_id WHERE sl.owner_session_id IS NULL AND sl.state='READY' AND sr.state='READY' AND (r.last_leased_at IS NULL OR r.last_leased_at<=?) ORDER BY sl.id,sr.repository_id`, hotBefore)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ColdRepositoryCandidate
	for rows.Next() {
		var candidate ColdRepositoryCandidate
		var root, lastLeasedAt string
		if err := rows.Scan(&candidate.SlotID, &candidate.WorkspaceID, &candidate.RepositoryID, &candidate.WorktreePath, &root, &lastLeasedAt); err != nil {
			return nil, err
		}
		if include != nil && !include(root, lastLeasedAt) {
			continue
		}
		out = append(out, candidate)
	}
	return out, rows.Err()
}

func (s *Store) ScheduleColdRepositoryRemoval(ctx context.Context, candidate ColdRepositoryCandidate) (Job, bool, error) {
	job, err := newJob("REMOVE_REPOSITORY", candidate.WorkspaceID, candidate.SlotID, "")
	if err != nil {
		return Job{}, false, err
	}
	job.RepositoryID = candidate.RepositoryID
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE slot_repositories SET state='RETIRING' WHERE slot_id=? AND repository_id=? AND state='READY' AND EXISTS (SELECT 1 FROM slots WHERE id=? AND owner_session_id IS NULL AND state IN ('READY','RETIRING'))`, candidate.SlotID, candidate.RepositoryID, candidate.SlotID)
	if err != nil {
		return Job{}, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Job{}, false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE slots SET state='RETIRING',updated_at=? WHERE id=? AND state IN ('READY','RETIRING')`, now(), candidate.SlotID); err != nil {
		return Job{}, false, err
	}
	if err := insertJob(ctx, tx, job); err != nil {
		return Job{}, false, err
	}
	return job, true, tx.Commit()
}

func (s *Store) FinishColdRepositoryRemoval(ctx context.Context, slotID, repositoryID string) error {
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 削除した directory の identity を残すと、再準備で作り直した directory が別物と判定されて隔離される。
	// 空の record は新規作成と同じく Early Ready で記録し直される。
	if _, err := tx.ExecContext(ctx, `UPDATE slot_repositories SET state='COLD',dir_identity=NULL WHERE slot_id=? AND repository_id=? AND state IN ('RETIRING','COLD')`, slotID, repositoryID); err != nil {
		return err
	}
	var remaining int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM slot_repositories WHERE slot_id=? AND state='RETIRING'`, slotID).Scan(&remaining); err != nil {
		return err
	}
	if remaining == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE slots SET state='READY',updated_at=? WHERE id=? AND state='RETIRING'`, now(), slotID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// StandbyGCCandidates は待機枠数を超えた READY と、すべての STALE を削除候補として返す。
// warm は workspace root ごとの実効待機枠数を返す。root が空の行は workspace 未紐付けなので global 値で判定する。
func (s *Store) StandbyGCCandidates(ctx context.Context, warm func(root string) int) ([]StandbyGCCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sl.id,sl.workspace_id,rt.path||'/'||sl.rel_path,sl.state,COALESCE(sl.ready_at,sl.created_at),COALESCE(w.root_path,'') FROM slots sl JOIN roots rt ON rt.id=sl.root_id LEFT JOIN workspaces w ON w.id=sl.workspace_id WHERE sl.owner_session_id IS NULL AND sl.state IN ('READY','STALE') ORDER BY sl.workspace_id,COALESCE(sl.ready_at,sl.created_at) DESC,sl.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	kept := map[string]int{}
	var out []StandbyGCCandidate
	for rows.Next() {
		var candidate StandbyGCCandidate
		// ready_at は新しい順の並べ替えにだけ使う。保持期限との比較は待機枠数で決まるため行わない。
		var readyAt string
		var root string
		if err := rows.Scan(&candidate.SlotID, &candidate.WorkspaceID, &candidate.Path, &candidate.State, &readyAt, &root); err != nil {
			return nil, err
		}
		effectiveWarm := warm(root)
		if candidate.State == "STALE" {
			out = append(out, candidate)
			continue
		}
		if kept[candidate.WorkspaceID] >= effectiveWarm {
			out = append(out, candidate)
			continue
		}
		kept[candidate.WorkspaceID]++
	}
	return out, rows.Err()
}

// ScheduleRemoval は保存済みとみなせる slot の削除を予約し、予約できなければ changed=false を返す。
// 未保全の submodule 作業を持つ slot は同じ compare-and-swap で弾く。候補を読んでから予約するまでに
// snapshot が保護を追加しても消さないためである。明示的な破棄は ScheduleDiscardRemoval が担う。
func (s *Store) ScheduleRemoval(ctx context.Context, slotID, sessionID string) (Job, bool, error) {
	job, err := newJob("REMOVE", "", slotID, sessionID)
	if err != nil {
		return Job{}, false, err
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	var workspaceID string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(workspace_id,'') FROM slots WHERE id=?`, slotID).Scan(&workspaceID); err != nil {
		return Job{}, false, err
	}
	job.WorkspaceID = workspaceID
	res, err := tx.ExecContext(ctx, `UPDATE slots SET state='REMOVING',owner_session_id=NULL,updated_at=? WHERE id=? AND ((owner_session_id IS NULL AND state IN ('READY','STALE')) OR (state='SNAPSHOTTED' AND COALESCE(failure_code,'')<>?
 AND COALESCE(owner_session_id,(SELECT id FROM sessions WHERE slot_id=slots.id ORDER BY archived_at DESC, id DESC LIMIT 1),'')=?))
 AND NOT EXISTS (SELECT 1 FROM unsaved_submodules us WHERE us.slot_id=slots.id)`, now(), slotID, RetainedWorktreeChanged, sessionID)
	if err != nil {
		return Job{}, false, err
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		return Job{}, false, nil
	}
	if err := insertJob(ctx, tx, job); err != nil {
		return Job{}, false, err
	}
	return job, true, tx.Commit()
}

// FinishRemoval は削除の完了を記録し、必要なら補充の再確認 job を同じ transaction で予約して返す。
// job を返すのは、削除で減った待機枠を補う契機が他に無いためである。
// 予約まで同じ transaction に閉じることで、daemon がこの直後に落ちても PENDING の job として再開できる。
func (s *Store) FinishRemoval(ctx context.Context, slotID string) (Job, error) {
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	t := now()
	res, err := tx.ExecContext(ctx, `UPDATE slots SET state='ARCHIVED',updated_at=?,failure_code=NULL,failure_detail_path=NULL WHERE id=? AND state IN ('REMOVING','ARCHIVED')`, t, slotID)
	if err != nil {
		return Job{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Job{}, fmt.Errorf("slot %s state compare-and-swap failed", slotID)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events(time,level,kind,workspace_id,slot_id,message) SELECT ?,'info','slot_transition',workspace_id,id,? FROM slots WHERE id=?`, t, "state=ARCHIVED failure_code=", slotID); err != nil {
		return Job{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM standby_replenish_exclusions WHERE slot_id=?`, slotID); err != nil {
		return Job{}, err
	}
	// 実体が消えた後は保護する対象が無いので、未保全 submodule の記録も同じ transaction で片付ける。
	if _, err := tx.ExecContext(ctx, `DELETE FROM unsaved_submodules WHERE slot_id=?`, slotID); err != nil {
		return Job{}, err
	}
	job, err := replenishAfterRemovalTx(ctx, tx, slotID)
	if err != nil {
		return Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return Job{}, err
	}
	return job, nil
}

// replenishAfterRemovalTx は削除した slot の workspace に補充の再確認を予約する。
// 現行 generation の slot だけを対象にするのは、旧 generation の削除では現行の待機枠が減らないためである。
// clean の実行中は補充自体を止めているので予約しない。
func replenishAfterRemovalTx(ctx context.Context, tx *sql.Tx, slotID string) (Job, error) {
	var workspaceID string
	err := tx.QueryRowContext(ctx, `SELECT sl.workspace_id FROM slots sl JOIN workspaces w ON w.id=sl.workspace_id
		WHERE sl.id=? AND sl.generation=w.generation`, slotID).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, nil
	}
	if err != nil {
		return Job{}, err
	}
	if err := assertNoActiveClean(ctx, tx); err != nil {
		if errors.Is(err, ErrCleanInProgress) {
			return Job{}, nil
		}
		return Job{}, err
	}
	job, created, err := ensureStandbyJobTx(ctx, tx, workspaceID)
	if err != nil || !created {
		return Job{}, err
	}
	return job, nil
}

// FailedSlotIDs は workspace に属する未所有の FAILED slot を返す。
func (s *Store) FailedSlotIDs(ctx context.Context, workspaceID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM slots WHERE workspace_id=? AND owner_session_id IS NULL AND state='FAILED'`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ScheduleFailedSlotRemoval は FAILED slot の物理 worktree を retired にして row を ARCHIVED へ進める。
// ScheduleRemoval（READY/STALE/SNAPSHOTTED）とは別に、ForgetWorkspace が非 ARCHIVED slot を拒否しても
// 回収不能な FAILED worktree を残さないために用意する。FAILED を安全済みと扱えない理由は ForgetWorkspace を参照する。
func (s *Store) ScheduleFailedSlotRemoval(ctx context.Context, slotID string) (Job, bool, error) {
	job, err := newJob("REMOVE", "", slotID, "")
	if err != nil {
		return Job{}, false, err
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	var workspaceID string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(workspace_id,'') FROM slots WHERE id=?`, slotID).Scan(&workspaceID); err != nil {
		return Job{}, false, err
	}
	job.WorkspaceID = workspaceID
	res, err := tx.ExecContext(ctx, `UPDATE slots SET state='REMOVING',owner_session_id=NULL,updated_at=? WHERE id=? AND owner_session_id IS NULL AND state='FAILED'`, now(), slotID)
	if err != nil {
		return Job{}, false, err
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		return Job{}, false, nil
	}
	if err := insertJob(ctx, tx, job); err != nil {
		return Job{}, false, err
	}
	return job, true, tx.Commit()
}

// CountMetadataCandidates は指定 threshold で PruneMetadata が remove または tombstone する row 数を、変更せずに返す。
// `wx gc --dry-run` を支え、報告値に TTL 切れ event と完了 job metadata を含めて最高の GC priority tier と一致させる。
func (s *Store) CountMetadataCandidates(ctx context.Context, failedBefore, eventBefore, tombstoneBefore string) (int, error) {
	var jobs, events, tombstones, idempotency int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE (state='SUCCEEDED' OR state='FAILED') AND COALESCE(finished_at,started_at,not_before)<=?`, failedBefore).Scan(&jobs); err != nil {
		return 0, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE time<=?`, eventBefore).Scan(&events); err != nil {
		return 0, err
	}
	// PruneMetadata は agent_session_id を消して tombstone 化するため、処理済み session は候補ではない。
	// 数えると `wx gc --dry-run` が何も変わらない同じ作業を報告し続ける。
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE state='EXPIRED' AND expires_at<=? AND agent_session_id IS NOT NULL`, tombstoneBefore).Scan(&tombstones); err != nil {
		return 0, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rpc_idempotency WHERE expires_at<=?`, now()).Scan(&idempotency); err != nil {
		return 0, err
	}
	return jobs + events + tombstones + idempotency, nil
}

func (s *Store) PruneMetadata(ctx context.Context, failedBefore, eventBefore, tombstoneBefore string) error {
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE (state='SUCCEEDED' OR state='FAILED') AND COALESCE(finished_at,started_at,not_before)<=?`, failedBefore); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE time<=?`, eventBefore); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET agent_session_id=NULL WHERE state='EXPIRED' AND expires_at<=?`, tombstoneBefore); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rpc_idempotency WHERE expires_at<=?`, now()); err != nil {
		return err
	}
	return tx.Commit()
}

// GCCandidates は保持期限を過ぎた終了 worktree のうち、自動回収してよいものを返す。
// floor は最短の保持期間から作った緩い cutoff で、before が workspace root ごとの正確な cutoff を返す。
// root が空の行は workspace 未紐付け（slots.workspace_id が NULL）なので global 値で判定する。
// 未保全の submodule 作業を記録した slot は除く。自動と明示の削除の境界をここに置き、`wx clear` や `wx forget` が使う ScheduleRemoval 自体は変えない。
// commentlint:allow-long -- cutoff の二段構えと、自動回収だけを止める理由を 1 か所に残す
func (s *Store) GCCandidates(ctx context.Context, floor string, before func(root string) string) ([]GCCandidate, error) {
	return s.endedWorktreeCandidates(ctx, floor, before, false)
}

// ProtectedGCCandidates は、保持期限を過ぎていながら未保全の submodule 作業のために残す終了 worktree を返す。
// `wx gc` が「候補だが回収しない」ことを理由つきで報告できるようにするためだけに使う。
func (s *Store) ProtectedGCCandidates(ctx context.Context, floor string, before func(root string) string) ([]GCCandidate, error) {
	return s.endedWorktreeCandidates(ctx, floor, before, true)
}

func (s *Store) endedWorktreeCandidates(ctx context.Context, floor string, before func(root string) string, protected bool) ([]GCCandidate, error) {
	condition := `(COALESCE(sl.failure_code,'')=? OR EXISTS (SELECT 1 FROM unsaved_submodules us WHERE us.slot_id=sl.id))`
	if !protected {
		condition = "NOT " + condition
	}
	rows, err := s.db.QueryContext(ctx, `SELECT sl.id,se.id,rt.path||'/'||sl.rel_path,COALESCE(w.root_path,''),se.archived_at,COALESCE(sl.failure_code,'')
 FROM slots sl JOIN roots rt ON rt.id=sl.root_id LEFT JOIN workspaces w ON w.id=sl.workspace_id
 JOIN sessions se ON se.id=COALESCE(sl.owner_session_id,(SELECT id FROM sessions WHERE slot_id=sl.id ORDER BY archived_at DESC, id DESC LIMIT 1))
 WHERE sl.state='SNAPSHOTTED' AND se.archived_at<=? AND `+condition, floor, RetainedWorktreeChanged)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GCCandidate
	for rows.Next() {
		var x GCCandidate
		var root, archivedAt string
		if err := rows.Scan(&x.SlotID, &x.SessionID, &x.Path, &root, &archivedAt, &x.FailureCode); err != nil {
			return nil, err
		}
		if before != nil && archivedAt > before(root) {
			continue
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// QuarantinedGCCandidate は retention を過ぎた隔離 slot の削除候補である。
type QuarantinedGCCandidate struct{ SlotID, Path, FailureCode string }

// quarantinedRemovable は、隔離・失敗 slot の worktree を誰も使っていないことを表す SQL 条件である。slots の別名は sl とする。
// 候補抽出と削除予約が同じ条件を使い、抽出後に始まった処理も予約の compare-and-swap で弾く。
// 隔離 slot は DRAINING へ戻らず返却が進まないので、使用を終えた owner session が残っていても回収する。
// 使用中の session（STARTING・ACTIVE・UNBOUND・RESTORING）は返却が owner を外すまで待つ。
// commentlint:allow-long -- owner の残る隔離 slot を回収してよい条件と、待つ条件を 1 か所に残す
const quarantinedRemovable = `sl.state IN ('QUARANTINED','FAILED')
 AND (sl.owner_session_id IS NULL OR (sl.state='QUARANTINED' AND EXISTS (SELECT 1 FROM sessions ow WHERE ow.id=sl.owner_session_id
   AND ow.state IN ('RELEASING','SNAPSHOTTING','ARCHIVED','EXPIRED','QUARANTINED'))))
 AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.slot_id=sl.id AND j.state='RUNNING')
 AND NOT EXISTS (SELECT 1 FROM sessions pa JOIN sessions child ON child.parent_session_id=pa.id JOIN jobs j ON j.session_id=child.id
   WHERE pa.slot_id=sl.id AND j.kind='RESTORE' AND j.state IN ('PENDING','RUNNING'))`

// QuarantinedGCCandidates は保持期限を過ぎた隔離・失敗 slot を返す。
// 期限は隔離した時刻、または隔離後に使用中の session が返却された時刻（updated_at）から数える。使用中の session や処理が関わる行は候補にしない。
func (s *Store) QuarantinedGCCandidates(ctx context.Context, before string) ([]QuarantinedGCCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sl.id,rt.path||'/'||sl.rel_path,COALESCE(sl.failure_code,'')
		FROM slots sl JOIN roots rt ON rt.id=sl.root_id
		WHERE sl.updated_at<=? AND `+quarantinedRemovable+` ORDER BY sl.id`, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuarantinedGCCandidate
	for rows.Next() {
		var candidate QuarantinedGCCandidate
		if err := rows.Scan(&candidate.SlotID, &candidate.Path, &candidate.FailureCode); err != nil {
			return nil, err
		}
		out = append(out, candidate)
	}
	return out, rows.Err()
}

// SlotAgentSessions は slot を使った session のうち、agent process を登録したものを返す。
// プロセスの生存は DB から分からないため、呼び出し側が削除を予約する前に確かめる。
func (s *Store) SlotAgentSessions(ctx context.Context, slotID string) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,agent_pid,COALESCE(released_at,'') FROM sessions WHERE slot_id=? AND COALESCE(agent_pid,0)>0 ORDER BY id`, slotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var session Session
		if err := rows.Scan(&session.ID, &session.AgentPID, &session.ReleasedAt); err != nil {
			return nil, err
		}
		out = append(out, session)
	}
	return out, rows.Err()
}

// ScheduleQuarantinedRemoval は隔離 slot を REMOVING へ移し、REMOVE job を予約する。
// 過去の待機 job は取り消し、返却の途中で止まった owner session は保存する実体が無くなるので EXPIRED に終端させる。
// それ以外の session と snapshot の記録は変えない。
func (s *Store) ScheduleQuarantinedRemoval(ctx context.Context, slotID string) (Job, bool, error) {
	job, err := newJob("REMOVE", "", slotID, "")
	if err != nil {
		return Job{}, false, err
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	var ownerID string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(workspace_id,''),COALESCE(owner_session_id,'') FROM slots WHERE id=?`, slotID).Scan(&job.WorkspaceID, &ownerID); err != nil {
		return Job{}, false, err
	}
	t := now()
	res, err := tx.ExecContext(ctx, `UPDATE slots AS sl SET state='REMOVING',owner_session_id=NULL,updated_at=? WHERE sl.id=? AND `+quarantinedRemovable, t, slotID)
	if err != nil {
		return Job{}, false, err
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		return Job{}, false, nil
	}
	if err := expireInterruptedReleaseTx(ctx, tx, ownerID, slotID, t); err != nil {
		return Job{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state='FAILED',finished_at=?,error_code='SUPERSEDED_BY_REMOVAL' WHERE slot_id=? AND state='PENDING'`, t, slotID); err != nil {
		return Job{}, false, err
	}
	if err := insertJob(ctx, tx, job); err != nil {
		return Job{}, false, err
	}
	return job, true, tx.Commit()
}

// expireInterruptedReleaseTx は隔離で返却が止まった session を終端させ、終端したことを記録する。
// RELEASING・SNAPSHOTTING のまま残すと、wx forget が使用中として断り続け、この session からの復元も保存の完了を待ち続ける。
func expireInterruptedReleaseTx(ctx context.Context, tx *sql.Tx, sessionID, slotID, at string) error {
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET state='EXPIRED',pending_agent_session_id=NULL,released_at=COALESCE(released_at,?),archived_at=COALESCE(archived_at,?),expires_at=?
		WHERE id=? AND state IN ('RELEASING','SNAPSHOTTING')`, at, at, at, sessionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO events(time,level,kind,workspace_id,slot_id,session_id,message) SELECT ?,'warn','session_expired',workspace_id,id,?,? FROM slots WHERE id=?`,
		at, sessionID, "release interrupted by quarantine; worktree scheduled for removal", slotID)
	return err
}

func (s *Store) MarkSlotArchived(ctx context.Context, id string) error {
	return s.SetSlotState(ctx, id, []string{"SNAPSHOTTED"}, "ARCHIVED", "")
}
