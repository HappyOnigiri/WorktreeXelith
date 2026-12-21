package state

import (
	"context"
	"errors"
)

// LeaseLink は返却された貸出が残した symlink の記録である。
type LeaseLink struct {
	SessionID, Path, Target string
}

// leaseLinkInUse は、symlink を持つ session s とその親 pa がどちらも使用中であることを表す条件である。
// 親の終了も条件に含めるのは、子の返却より先に走る親の snapshot へ symlink を入れないためである。
const leaseLinkInUse = `(s.state IN ('STARTING','ACTIVE','UNBOUND','RESTORING') AND (pa.id IS NULL OR pa.state IN ('STARTING','ACTIVE','UNBOUND','RESTORING')))`

// ReturnedLeaseLinks は後始末が必要な symlink の記録を返す。
func (s *Store) ReturnedLeaseLinks(ctx context.Context) ([]LeaseLink, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id,s.lease_link_path,COALESCE(s.lease_link_target,'') FROM sessions s LEFT JOIN sessions pa ON pa.id=s.lease_owner_session_id
		WHERE s.lease_link_path IS NOT NULL AND NOT `+leaseLinkInUse)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LeaseLink
	for rows.Next() {
		var link LeaseLink
		if err := rows.Scan(&link.SessionID, &link.Path, &link.Target); err != nil {
			return nil, err
		}
		out = append(out, link)
	}
	return out, rows.Err()
}

// ConfirmLeaseLink は symlink を作った貸出がまだ使用中かを確かめる。
// 成功した後に始まる後始末は必ず作成済みの symlink を見るので、呼び出し側は失敗時だけ自分で消せばよい。
func (s *Store) ConfirmLeaseLink(ctx context.Context, id, token string) error {
	if _, err := s.Session(ctx, id, token); err != nil {
		return err
	}
	var active int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions s LEFT JOIN sessions pa ON pa.id=s.lease_owner_session_id
		WHERE s.id=? AND s.lease_link_path IS NOT NULL AND `+leaseLinkInUse, id).Scan(&active); err != nil {
		return err
	}
	if active != 1 {
		return errors.New("the lease was returned before its link was created")
	}
	return nil
}

// ClearLeaseLink は後始末が済んだ symlink の記録を消す。
func (s *Store) ClearLeaseLink(ctx context.Context, link LeaseLink) error {
	s.writer.Lock()
	defer s.writer.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET lease_link_path=NULL,lease_link_target=NULL WHERE id=? AND lease_link_path=?`, link.SessionID, link.Path)
	return err
}
