package state

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
)

type Session struct {
	ID, WorkspaceID, SlotID, ParentSessionID, State, AgentKind, AgentSessionID, PendingAgentSessionID, CreatedAt, ReleasedAt, ArchivedAt, ExpiresAt string
	// LeaseKind は貸出の性質（agent / path / shell / command）である。
	// LeaseExpiresAt は agent 以外の貸出に付く lease.ttl の期限で、
	// LeaseOwnerSessionID は wx new を呼んだ親 session を指す。
	LeaseKind, LeaseExpiresAt, LeaseOwnerSessionID string
	TokenHash                                      []byte
	ClientPID, AgentPID                            int
	// LeaseOwnerPID は wx -n の起動元プロセスで、その終了がこの貸出の返却契機になる。
	// 随伴 client を表す ClientPID とは別に持つ。終了要求に応答できる相手ではないため、
	// wx clear --all の即時返却・wx release の拒否・lease.ttl 掃引の判定には使わない。
	LeaseOwnerPID int
	// LeaseLinkPath は wx new --link が貸出先への symlink を置く絶対パスで、後始末が済むと空になる。
	LeaseLinkPath string
	// LeaseLinkTarget はその symlink が指す貸出先の絶対パスで、LeaseLinkPath と一緒に記録する。
	LeaseLinkTarget string
}

// LeaseKind の値。agent は既存の agent 起動で、既定値でもある。
const (
	LeaseKindAgent   = "agent"
	LeaseKindPath    = "path"
	LeaseKindShell   = "shell"
	LeaseKindCommand = "command"
)

// sessionColumns は full-row の session read 全てで共有する column list である。
const sessionColumns = `id,COALESCE(workspace_id,''),slot_id,COALESCE(parent_session_id,''),state,agent_kind,COALESCE(agent_session_id,''),COALESCE(pending_agent_session_id,''),lease_kind,COALESCE(lease_expires_at,''),COALESCE(lease_owner_session_id,''),COALESCE(client_pid,0),COALESCE(agent_pid,0),COALESCE(lease_owner_pid,0),COALESCE(lease_link_path,''),COALESCE(lease_link_target,''),session_token_hash,created_at,COALESCE(released_at,''),COALESCE(archived_at,''),COALESCE(expires_at,'')`

// sessionInsertColumns と sessionInsertPlaceholders は session の新規登録で共有する。
// 貸出属性の列を足し忘れた登録経路が残らないよう、列名と placeholder を1か所で持つ。
const (
	sessionInsertColumns      = `id,workspace_id,slot_id,parent_session_id,state,agent_kind,lease_kind,lease_expires_at,lease_owner_session_id,client_pid,lease_owner_pid,lease_link_path,lease_link_target,session_token_hash,requested_branch_spec,created_at,pending_agent_session_id`
	sessionInsertPlaceholders = `?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?`
)

// sessionInsertArgs は sessionInsertColumns と同じ順で登録引数を組む。
// lease_kind が空の Session は従来の agent 起動として扱う。
func sessionInsertArgs(session Session, createdAt string) []any {
	kind := session.LeaseKind
	if kind == "" {
		kind = LeaseKindAgent
	}
	return []any{
		session.ID, nullString(session.WorkspaceID), session.SlotID, nullString(session.ParentSessionID), session.State, session.AgentKind,
		kind, nullString(session.LeaseExpiresAt), nullString(session.LeaseOwnerSessionID),
		session.ClientPID, session.LeaseOwnerPID, nullString(session.LeaseLinkPath), nullString(session.LeaseLinkTarget), session.TokenHash, "", createdAt, nullString(session.PendingAgentSessionID),
	}
}

func (s *Store) LeaseReady(ctx context.Context, slotID string, session Session) error {
	_, _, err := s.LeaseReadyWithReplenishment(ctx, slotID, session)
	return err
}

// LeaseReadyWithReplenishment は検証済み READY slot の通常貸出を補充許可の記録と同じ transaction で確定する。
// 戻り値の Job は、貸出直後の不足を再確認する ENSURE_STANDBY が新規登録された場合に有効である。
func (s *Store) LeaseReadyWithReplenishment(ctx context.Context, slotID string, session Session) (Job, bool, error) {
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	if err := assertNoActiveClean(ctx, tx); err != nil {
		return Job{}, false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE slots SET state='LEASED',owner_session_id=?,last_used_at=?,updated_at=? WHERE id=? AND state='READY'`, session.ID, now(), now(), slotID)
	if err != nil {
		return Job{}, false, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return Job{}, false, errors.New("slot is no longer READY")
	}
	var coldRepositories int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM slot_repositories WHERE slot_id=? AND state='COLD'`, slotID).Scan(&coldRepositories); err != nil {
		return Job{}, false, err
	}
	if coldRepositories != 0 {
		return Job{}, false, errors.New("slot has COLD repositories; use the cold preparation path")
	}
	session.SlotID = slotID
	_, err = tx.ExecContext(ctx, `INSERT INTO sessions(`+sessionInsertColumns+`) VALUES(`+sessionInsertPlaceholders+`)`, sessionInsertArgs(session, now())...)
	if err != nil {
		return Job{}, false, err
	}
	if err := insertCurrentSessionRepositories(ctx, tx, session.ID, session.WorkspaceID, slotID); err != nil {
		return Job{}, false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE repositories SET last_leased_at=? WHERE id IN (SELECT repository_id FROM workspace_repositories WHERE workspace_id=?)`, now(), session.WorkspaceID)
	if err != nil {
		return Job{}, false, err
	}
	replenishJob, created, _, err := recordStandbySuccessTx(ctx, tx, session.ID, true)
	if err != nil {
		return Job{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Job{}, false, err
	}
	return replenishJob, created, nil
}

func (s *Store) LeaseReadyWithCold(ctx context.Context, slotID string, session Session) (Job, error) {
	job, err := newJob("PREPARE", session.WorkspaceID, slotID, session.ID)
	if err != nil {
		return Job{}, err
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if err := assertNoActiveClean(ctx, tx); err != nil {
		return Job{}, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE slots SET state='PREPARING',preparation_started_at=NULL,early_ready_at=NULL,owner_session_id=?,last_used_at=?,updated_at=? WHERE id=? AND state='READY' AND owner_session_id IS NULL`, session.ID, now(), now(), slotID)
	if err != nil {
		return Job{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Job{}, errors.New("slot is no longer READY")
	}
	res, err = tx.ExecContext(ctx, `UPDATE slot_repositories SET state='PREPARING' WHERE slot_id=? AND state='COLD'`, slotID)
	if err != nil {
		return Job{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Job{}, errors.New("slot has no COLD repositories")
	}
	session.SlotID, session.State = slotID, "STARTING"
	if _, err = tx.ExecContext(ctx, `INSERT INTO sessions(`+sessionInsertColumns+`) VALUES(`+sessionInsertPlaceholders+`)`, sessionInsertArgs(session, now())...); err != nil {
		return Job{}, err
	}
	if err := insertCurrentSessionRepositories(ctx, tx, session.ID, session.WorkspaceID, slotID); err != nil {
		return Job{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE repositories SET last_leased_at=? WHERE id IN (SELECT repository_id FROM workspace_repositories WHERE workspace_id=?)`, now(), session.WorkspaceID); err != nil {
		return Job{}, err
	}
	if err := insertJob(ctx, tx, job); err != nil {
		return Job{}, err
	}
	return job, tx.Commit()
}

func (s *Store) MarkSessionState(ctx context.Context, id string, from []string, to string) error {
	s.writer.Lock()
	defer s.writer.Unlock()
	args := append([]any{to, to, now(), to, now(), id}, stringsToAny(from)...)
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET state=?,started_at=CASE WHEN ?='ACTIVE' THEN COALESCE(started_at,?) ELSE started_at END,released_at=CASE WHEN ?='RELEASING' THEN COALESCE(released_at,?) ELSE released_at END WHERE id=? AND state IN (`+placeholders(len(from))+`)`, args...)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return fmt.Errorf("session %s state compare-and-swap failed", id)
	}
	return nil
}

func scanSession(row *sql.Row) (Session, error) {
	var x Session
	err := row.Scan(&x.ID, &x.WorkspaceID, &x.SlotID, &x.ParentSessionID, &x.State, &x.AgentKind, &x.AgentSessionID, &x.PendingAgentSessionID,
		&x.LeaseKind, &x.LeaseExpiresAt, &x.LeaseOwnerSessionID,
		&x.ClientPID, &x.AgentPID, &x.LeaseOwnerPID, &x.LeaseLinkPath, &x.LeaseLinkTarget, &x.TokenHash, &x.CreatedAt, &x.ReleasedAt, &x.ArchivedAt, &x.ExpiresAt)
	return x, err
}

func (s *Store) Session(ctx context.Context, id, token string) (Session, error) {
	x, err := scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id=?`, id))
	if err != nil {
		return Session{}, err
	}
	if subtle.ConstantTimeCompare(x.TokenHash, HashToken(token)) != 1 {
		return Session{}, errors.New("session authentication failed")
	}
	return x, nil
}

func (s *Store) SessionByID(ctx context.Context, id string) (Session, error) {
	return scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id=?`, id))
}

func (s *Store) RegisterAgentProcess(ctx context.Context, id, token string, pid int) error {
	if pid <= 0 {
		return errors.New("agent process ID must be positive")
	}
	if _, err := s.Session(ctx, id, token); err != nil {
		return err
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET agent_pid=? WHERE id=? AND state IN ('STARTING','ACTIVE','UNBOUND','RESTORING')`, pid, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("session is no longer active")
	}
	return nil
}

func (s *Store) BindAgentSession(ctx context.Context, id, agentID string, replaces ...string) error {
	_, err := s.BindAgentSessionFromHook(ctx, id, agentID, "", replaces...)
	return err
}

// BindAgentSessionFromHook は SessionStart の source に応じて native ID を紐付ける。
// Codex の補助 thread は紐付けを変更せず、primary=false を返す。
func (s *Store) BindAgentSessionFromHook(ctx context.Context, id, agentID, source string, replaces ...string) (bool, error) {
	return s.BindAgentSessionWithForkSource(ctx, id, agentID, source, "", replaces...)
}

// BindAgentSessionWithForkSource は fork 元を初回登録の照合に使い、元の紐付けを維持する。
func (s *Store) BindAgentSessionWithForkSource(ctx context.Context, id, agentID, source, forkSource string, replaces ...string) (primary bool, err error) {
	if len(replaces) > 1 {
		return false, errors.New("at most one agent session replacement source is allowed")
	}
	replacesAgentID := ""
	if len(replaces) == 1 {
		replacesAgentID = replaces[0]
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var binding agentSessionBinding
	if err := tx.QueryRowContext(ctx, `SELECT agent_kind,COALESCE(parent_session_id,''),state,COALESCE(pending_agent_session_id,''),COALESCE(agent_session_id,'') FROM sessions WHERE id=?`, id).Scan(&binding.kind, &binding.parent, &binding.state, &binding.pendingID, &binding.currentID); err != nil {
		return false, err
	}
	if forkSource != "" {
		replacesAgentID, err = binding.forkReplacement(forkSource, agentID, replacesAgentID)
		if err != nil {
			return false, err
		}
	}
	claudeClear := binding.kind == "claude" && source == "clear" && replacesAgentID == ""
	claudeResume := binding.kind == "claude" && source == "resume" && binding.state != "RESTORING" && binding.currentID != "" && binding.currentID != agentID
	if (claudeClear && binding.currentID != agentID) || claudeResume {
		// Claude の clear と resume には旧 ID がないため、この transaction で読んだ ID を置換元にする。
		replacesAgentID = binding.currentID
	}
	if replacesAgentID != "" {
		// Rewind/fork が示す旧 ID が変化済みなら、遅れて届いた hook として拒否する。
		if binding.currentID != replacesAgentID {
			return false, errors.New("agent session mapping changed before replacement")
		}
		var ownerID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE agent_kind=? AND agent_session_id=? AND id<>?
			UNION ALL
			SELECT id FROM sessions WHERE ? AND agent_kind=? AND state='RESTORING' AND pending_agent_session_id=? AND id<>?
			LIMIT 1`, binding.kind, agentID, id, claudeResume, binding.kind, agentID, id).Scan(&ownerID)
		switch {
		case err == nil:
			return false, errors.New("replacement agent session is already bound")
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
		res, err := tx.ExecContext(ctx, `UPDATE sessions SET agent_session_id=?,state=CASE WHEN state='STARTING' THEN 'ACTIVE' ELSE state END,started_at=COALESCE(started_at,?),last_heartbeat_at=?
			WHERE id=? AND agent_session_id=? AND (NOT ? OR state IN ('STARTING','ACTIVE','UNBOUND','RESTORING'))
			AND (NOT ? OR state='ACTIVE')`, agentID, now(), now(), id, replacesAgentID, claudeClear, claudeResume)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return false, errors.New("agent session mapping changed during replacement")
		}
		return true, tx.Commit()
	}
	if binding.state == "RESTORING" {
		if binding.pendingID == agentID {
			res, err := tx.ExecContext(ctx, `UPDATE sessions SET started_at=COALESCE(started_at,?),last_heartbeat_at=? WHERE id=? AND state='RESTORING' AND pending_agent_session_id=?`, now(), now(), id, agentID)
			if err != nil {
				return false, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return false, errors.New("restoring session changed during binding")
			}
			return true, tx.Commit()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET pending_agent_session_id=NULL WHERE id=? AND state='RESTORING'`, id); err != nil {
			return false, err
		}
	}
	if binding.kind == "codex" && binding.parent == "" && binding.state == "ACTIVE" && binding.currentID != "" && binding.currentID != agentID && (source == "startup" || source == "fork") {
		return false, nil
	}
	if binding.parent != "" && !claudeClear {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET agent_session_id=NULL WHERE agent_kind=? AND agent_session_id=? AND id<>?`, binding.kind, agentID, id); err != nil {
			return false, err
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET agent_session_id=?,state=CASE WHEN state='STARTING' THEN 'ACTIVE' ELSE state END,started_at=COALESCE(started_at,?),last_heartbeat_at=? WHERE id=? AND (agent_session_id IS NULL OR agent_session_id=?)`, agentID, now(), now(), id, agentID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return false, errors.New("agent session is already bound or mapping is ambiguous")
	}
	return true, tx.Commit()
}

func (s *Store) FindByAgentSession(ctx context.Context, kind, agentID string) (Session, error) {
	return scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE agent_kind=? AND agent_session_id=?`, kind, agentID))
}

func (s *Store) Heartbeat(ctx context.Context, id, token string) error {
	if _, err := s.Session(ctx, id, token); err != nil {
		return err
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_heartbeat_at=? WHERE id=? AND state IN ('STARTING','ACTIVE','UNBOUND','RESTORING')`, now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("session is no longer active")
	}
	return nil
}

type OrphanCandidate struct {
	ID, WorkspaceID, SlotID string
	ClientPID, AgentPID     int
}

// OrphanCandidates は heartbeat が切れた使用中 session を返す。
// path 貸出（wx new）は heartbeat を張らないため除外する。除外を忘れると wx new の worktree は
// 45 秒で保存・返却される。shell / command 貸出は client を持つので回収対象に残す。
func (s *Store) OrphanCandidates(ctx context.Context, heartbeatBefore string) ([]OrphanCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,COALESCE(workspace_id,''),slot_id,COALESCE(client_pid,0),COALESCE(agent_pid,0) FROM sessions
		WHERE state IN ('STARTING','ACTIVE','UNBOUND','RESTORING') AND lease_kind<>'path' AND COALESCE(last_heartbeat_at,created_at)<=?`, heartbeatBefore)
	if err != nil {
		return nil, err
	}
	return scanOrphanCandidates(rows)
}

// ExpiredLeaseCandidates は lease.ttl の期限が来た agent 以外の貸出を返す。
// agent 起動は期限を持たず、期限による返却も既存の返却経路（保存してから返却）を通る。
func (s *Store) ExpiredLeaseCandidates(ctx context.Context, expiredAt string) ([]OrphanCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,COALESCE(workspace_id,''),slot_id,COALESCE(client_pid,0),COALESCE(agent_pid,0) FROM sessions
		WHERE state IN ('STARTING','ACTIVE') AND lease_kind<>'agent' AND lease_expires_at IS NOT NULL AND lease_expires_at<=?`, expiredAt)
	if err != nil {
		return nil, err
	}
	return scanOrphanCandidates(rows)
}

// OrphanedChildLeases は親 session が使用中でなくなった子貸出を返す。
// 親の終了で SubAgent 用の worktree もまとめて保存・返却するための抽出であり、
// resume chain 専用の parent_session_id とは別に lease_owner_session_id で結ぶ。
func (s *Store) OrphanedChildLeases(ctx context.Context) ([]OrphanCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ch.id,COALESCE(ch.workspace_id,''),ch.slot_id,COALESCE(ch.client_pid,0),COALESCE(ch.agent_pid,0)
		FROM sessions ch JOIN sessions pa ON pa.id=ch.lease_owner_session_id
		WHERE ch.state IN ('STARTING','ACTIVE') AND pa.state NOT IN ('STARTING','ACTIVE','UNBOUND','RESTORING')`)
	if err != nil {
		return nil, err
	}
	return scanOrphanCandidates(rows)
}

// PIDBoundLease は起動元プロセスの生存で寿命が決まる貸出である。
// LeaseOwnerPID は候補側には載せない。lease.ttl 掃引と親連動は client / agent の生存だけを見る契約で、
// そこへ所有 PID を混ぜると、環境変数で渡ってくる PID が ttl の上限を無効化できてしまう。
type PIDBoundLease struct {
	Candidate     OrphanCandidate
	LeaseOwnerPID int
}

// PIDBoundPathLeases は起動元プロセスを記録した path 貸出を返す。
// wx -n の agent が呼んだ wx new だけが該当し、素の端末からの wx new は lease_owner_pid を持たない。
// heartbeat は見ない。この貸出は heartbeat を張らず、返却契機は所有プロセスの終了だけである。
func (s *Store) PIDBoundPathLeases(ctx context.Context) ([]PIDBoundLease, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,COALESCE(workspace_id,''),slot_id,COALESCE(client_pid,0),COALESCE(agent_pid,0),COALESCE(lease_owner_pid,0) FROM sessions
		WHERE state IN ('STARTING','ACTIVE') AND lease_kind='path' AND COALESCE(lease_owner_pid,0)<>0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PIDBoundLease
	for rows.Next() {
		var lease PIDBoundLease
		c := &lease.Candidate
		if err := rows.Scan(&c.ID, &c.WorkspaceID, &c.SlotID, &c.ClientPID, &c.AgentPID, &lease.LeaseOwnerPID); err != nil {
			return nil, err
		}
		out = append(out, lease)
	}
	return out, rows.Err()
}

func scanOrphanCandidates(rows *sql.Rows) ([]OrphanCandidate, error) {
	defer rows.Close()
	var out []OrphanCandidate
	for rows.Next() {
		var candidate OrphanCandidate
		if err := rows.Scan(&candidate.ID, &candidate.WorkspaceID, &candidate.SlotID, &candidate.ClientPID, &candidate.AgentPID); err != nil {
			return nil, err
		}
		out = append(out, candidate)
	}
	return out, rows.Err()
}

// expireQuarantinedOwnerTx は隔離 slot を owner に持つ session を終端させ、slot の owner だけを外す。
// 隔離 slot は DRAINING へ進めないので、これを行わないと orphan reconcile が同じ解放を無限に再試行する。
// slot は QUARANTINED のまま残し、worktree にも snapshot にも触れない。
func expireQuarantinedOwnerTx(ctx context.Context, tx *sql.Tx, sessionID, slotID string) (bool, error) {
	t := now()
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET state='EXPIRED',pending_agent_session_id=NULL,released_at=COALESCE(released_at,?),archived_at=COALESCE(archived_at,?),expires_at=?
		WHERE id=? AND state IN ('STARTING','ACTIVE','UNBOUND','RESTORING')
		  AND EXISTS (SELECT 1 FROM slots sl WHERE sl.id=? AND sl.owner_session_id=? AND sl.state='QUARANTINED')`, t, t, t, sessionID, slotID, sessionID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	res, err = tx.ExecContext(ctx, `UPDATE slots SET owner_session_id=NULL,updated_at=? WHERE id=? AND owner_session_id=? AND state='QUARANTINED'`, t, slotID, sessionID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, errors.New("quarantined slot ownership changed before release")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events(time,level,kind,workspace_id,slot_id,session_id,message) SELECT ?,'warn','session_expired',workspace_id,id,?,? FROM slots WHERE id=?`,
		t, sessionID, "owner released from QUARANTINED slot", slotID); err != nil {
		return false, err
	}
	return true, nil
}

// Release は返却を進め、SNAPSHOT または REMOVE ジョブを作ったときに changed=true を返す。
// 隔離 slot による終端を区別する必要がある呼び出し側は ReleaseWithOutcome を使う。
func (s *Store) Release(ctx context.Context, sessionID, workspaceID, slotID string) (Job, bool, error) {
	job, changed, _, err := s.ReleaseWithOutcome(ctx, sessionID, workspaceID, slotID)
	return job, changed, err
}

// ReleaseWithOutcome は Release の結果に加えて、隔離 slot のため snapshot を作らず session を終端したかを返す。
// この終端では復旧 snapshot が残らないため、呼び出し側は成功として黙って閉じずに記録する。
func (s *Store) ReleaseWithOutcome(ctx context.Context, sessionID, workspaceID, slotID string) (Job, bool, bool, error) {
	return s.release(ctx, sessionID, workspaceID, slotID, false, "")
}

var errAgentSessionMismatch = errors.New("agent session does not own wx session")

// ReleaseWithAgentSessionOutcome は現在の native session が expectedAgentID と一致するときだけ返却する。
// matched=false は補助 thread の SessionEnd であり、返却に伴う副作用を一切行っていないことを表す。
func (s *Store) ReleaseWithAgentSessionOutcome(ctx context.Context, sessionID, workspaceID, slotID, expectedAgentID string) (job Job, changed, quarantineExpired, matched bool, err error) {
	job, changed, quarantineExpired, err = s.release(ctx, sessionID, workspaceID, slotID, false, expectedAgentID)
	if errors.Is(err, errAgentSessionMismatch) {
		return Job{}, false, false, false, nil
	}
	return job, changed, quarantineExpired, true, err
}

// ReleaseDiscardingWithOutcome は保存を省略する返却で、SNAPSHOT ジョブの代わりに REMOVE ジョブを同じ transaction で積む。
// 利用者が明示した `wx release --discard` / `wx clear --discard` 専用で、自動の返却経路からは呼ばない。
// slot が PREPARING で削除を予約できないときは、通常の返却と同じく changed=false を返して呼び出し側の後続経路へ委ねる。
func (s *Store) ReleaseDiscardingWithOutcome(ctx context.Context, sessionID, workspaceID, slotID string) (Job, bool, bool, error) {
	return s.release(ctx, sessionID, workspaceID, slotID, true, "")
}

// release は返却の本体で、discard が真なら保存を通さず削除を予約する。
// 隔離 slot による終端・UNBOUND/RESTORING の終端・PREPARING の保留・二重返却の冪等は discard の指定に依らず同じに扱う。
func (s *Store) release(ctx context.Context, sessionID, workspaceID, slotID string, discard bool, expectedAgentID string) (Job, bool, bool, error) {
	job, err := newJob("SNAPSHOT", workspaceID, slotID, sessionID)
	if err != nil {
		return Job{}, false, false, err
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, false, err
	}
	defer tx.Rollback()
	if expectedAgentID != "" {
		var currentAgentID string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(agent_session_id,'') FROM sessions WHERE id=?`, sessionID).Scan(&currentAgentID); err != nil {
			return Job{}, false, false, err
		}
		if currentAgentID != expectedAgentID {
			return Job{}, false, false, errAgentSessionMismatch
		}
	}
	expired, err := expireQuarantinedOwnerTx(ctx, tx, sessionID, slotID)
	if err != nil {
		return Job{}, false, false, err
	}
	if expired {
		return Job{}, false, true, tx.Commit()
	}
	var sessionState string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM sessions WHERE id=?`, sessionID).Scan(&sessionState); err != nil {
		return Job{}, false, false, err
	}
	if sessionState == "UNBOUND" || sessionState == "RESTORING" {
		job, err = newJob("REMOVE", workspaceID, slotID, "")
		if err != nil {
			return Job{}, false, false, err
		}
		timestamp := now()
		res, updateErr := tx.ExecContext(ctx, `UPDATE sessions SET state='EXPIRED',pending_agent_session_id=NULL,released_at=?,archived_at=?,expires_at=? WHERE id=? AND state IN ('UNBOUND','RESTORING')`, timestamp, timestamp, timestamp, sessionID)
		if updateErr != nil {
			return Job{}, false, false, updateErr
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return Job{}, false, false, nil
		}
		res, err = tx.ExecContext(ctx, `UPDATE slots SET state='REMOVING',owner_session_id=NULL,updated_at=? WHERE id=? AND state IN ('UNBOUND','RESTORING')`, timestamp, slotID)
		if err != nil {
			return Job{}, false, false, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return Job{}, false, false, errors.New("unbound slot state changed before release")
		}
		if err := insertJob(ctx, tx, job); err != nil {
			return Job{}, false, false, err
		}
		return job, true, false, tx.Commit()
	}
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET state='RELEASING',released_at=COALESCE(released_at,?) WHERE id=? AND state IN ('STARTING','ACTIVE')`, now(), sessionID)
	if err != nil {
		return Job{}, false, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return Job{}, false, false, nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE slots SET state='DRAINING',updated_at=? WHERE owner_session_id=? AND state='LEASED'`, now(), sessionID); err != nil {
		return Job{}, false, false, err
	}
	var slotState string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM slots WHERE id=? AND owner_session_id=?`, slotID, sessionID).Scan(&slotState); err != nil {
		return Job{}, false, false, err
	}
	if slotState == "PREPARING" {
		if err := tx.Commit(); err != nil {
			return Job{}, false, false, err
		}
		return Job{}, false, false, nil
	}
	if slotState != "DRAINING" {
		return Job{}, false, false, fmt.Errorf("slot %s cannot be released from %s", slotID, slotState)
	}
	if discard {
		job, err = newJob("REMOVE", workspaceID, slotID, "")
		if err != nil {
			return Job{}, false, false, err
		}
		// slot を REMOVING にできないまま REMOVE を積むと、削除ジョブが再試行を使い切って slot を隔離する。
		// そのため CAS の成功を確かめてからジョブを積む。
		timestamp := now()
		res, updateErr := tx.ExecContext(ctx, `UPDATE sessions SET state='EXPIRED',pending_agent_session_id=NULL,released_at=COALESCE(released_at,?),archived_at=?,expires_at=? WHERE id=? AND state='RELEASING'`, timestamp, timestamp, timestamp, sessionID)
		if updateErr != nil {
			return Job{}, false, false, updateErr
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return Job{}, false, false, errors.New("session state changed before discarding release")
		}
		res, err = tx.ExecContext(ctx, `UPDATE slots SET state='REMOVING',owner_session_id=NULL,updated_at=? WHERE id=? AND owner_session_id=? AND state='DRAINING'`, timestamp, slotID, sessionID)
		if err != nil {
			return Job{}, false, false, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return Job{}, false, false, errors.New("slot state changed before discarding release")
		}
	}
	if err := insertJob(ctx, tx, job); err != nil {
		return Job{}, false, false, err
	}
	return job, true, false, tx.Commit()
}
