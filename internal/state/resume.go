package state

import (
	"context"
	"database/sql"
	"errors"
)

var ErrResumeInProgress = errors.New("session is already being restored")

const RetainedWorktreeChanged = "RETAINED_WORKTREE_CHANGED"

const activeResumeQuery = `SELECT EXISTS(SELECT 1 FROM sessions
 WHERE parent_session_id=? AND state IN ('STARTING','RESTORING','ACTIVE','RELEASING','SNAPSHOTTING')
 AND (state='RESTORING' OR slot_id=(SELECT parent.slot_id FROM sessions parent WHERE parent.id=sessions.parent_session_id)))`

func (s *Store) CheckResumeInProgress(ctx context.Context, parent string) error {
	return checkResumeInProgress(s.db.QueryRowContext(ctx, activeResumeQuery, parent))
}

func checkResumeInProgress(row *sql.Row) error {
	var active bool
	if err := row.Scan(&active); err != nil {
		return err
	}
	if active {
		return ErrResumeInProgress
	}
	return nil
}

// LeaseRetainedSnapshot は検証済み slot の所有者・session 構成・会話 ID を同時に引き継ぐ。
func (s *Store) LeaseRetainedSnapshot(ctx context.Context, session Session, archivedAfter string) (bool, error) {
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := assertNoActiveClean(ctx, tx); err != nil {
		return false, err
	}
	if err := checkResumeInProgress(tx.QueryRowContext(ctx, activeResumeQuery, session.ParentSessionID)); err != nil {
		return false, err
	}
	t := now()
	res, err := tx.ExecContext(ctx, `UPDATE slots SET state='LEASED',owner_session_id=?,last_used_at=?,updated_at=?
 WHERE id=? AND workspace_id=? AND owner_session_id=? AND state='SNAPSHOTTED'
 AND COALESCE(failure_code,'')=''
 AND generation=(SELECT generation FROM workspaces WHERE id=slots.workspace_id)
 AND EXISTS (SELECT 1 FROM snapshots WHERE session_id=?)
 AND EXISTS (SELECT 1 FROM sessions se WHERE se.id=slots.owner_session_id AND se.state='ARCHIVED' AND se.archived_at>?)
 AND NOT EXISTS (SELECT 1 FROM snapshots WHERE session_id=? AND (status<>'ARCHIVED' OR expires_at<=?))
 AND NOT EXISTS (SELECT 1 FROM workspace_snapshots WHERE session_id=? AND (status<>'ARCHIVED' OR expires_at<=?))
 AND NOT EXISTS (SELECT 1 FROM unsaved_submodules WHERE slot_id=slots.id)`, session.ID, t, t,
		session.SlotID, session.WorkspaceID, session.ParentSessionID, session.ParentSessionID, archivedAfter, session.ParentSessionID, t, session.ParentSessionID, t)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	nativeID := session.PendingAgentSessionID
	if nativeID == "" {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(agent_session_id,'') FROM sessions WHERE id=? AND agent_kind=?`, session.ParentSessionID, session.AgentKind).Scan(&nativeID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	session.PendingAgentSessionID = ""
	session.State = "ACTIVE"
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(`+sessionInsertColumns+`) VALUES(`+sessionInsertPlaceholders+`)`, sessionInsertArgs(session, t)...); err != nil {
		return false, err
	}
	if err := copySessionRepositories(ctx, tx, session.ID, session.ParentSessionID); err != nil {
		return false, err
	}
	if nativeID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET agent_session_id=NULL WHERE id=? AND agent_kind=? AND agent_session_id=?`, session.ParentSessionID, session.AgentKind, nativeID); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET started_at=?,agent_session_id=? WHERE id=?`, t, nullString(nativeID), session.ID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repositories SET last_leased_at=? WHERE id IN (SELECT repository_id FROM session_repositories WHERE session_id=?)`, t, session.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ProtectRetainedWorktree は照合で変化が見つかった実体を自動回収から外し、診断を残す。
func (s *Store) ProtectRetainedWorktree(ctx context.Context, slotID, ownerID, path, reason string) error {
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	res, err := tx.ExecContext(ctx, `UPDATE slots SET failure_code=?, failure_detail_path=?,updated_at=? WHERE id=? AND owner_session_id=? AND state='SNAPSHOTTED'`,
		RetainedWorktreeChanged, path, t, slotID, ownerID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events(time,level,kind,slot_id,session_id,message) VALUES(?,'warn','retained_worktree_changed',?,?,?)`, t, slotID, ownerID, reason); err != nil {
		return err
	}
	return tx.Commit()
}
