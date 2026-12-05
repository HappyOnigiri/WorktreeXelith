package state

import (
	"context"
	"testing"
	"time"
)

func TestRetainedLeaseAllowsOlderSnapshotToExpireDuringNewLease(t *testing.T) {
	t.Parallel()
	store := openTestStore(t)
	seedWorkspace(t, store)
	ctx := context.Background()
	seedSnapshottedSlot(t, store, "retained")
	parent := "session-retained"
	if _, err := store.db.ExecContext(ctx, `UPDATE slots SET owner_session_id=? WHERE id='retained'`, parent); err != nil {
		t.Fatal(err)
	}
	snapshot := Snapshot{
		ID: "snapshot", SessionID: parent, RepositoryID: "repository", Status: "ARCHIVED",
		HeadOID: "head", HeadRef: "refs/wx/recovery/head", IndexTreeOID: "index", WorktreeOID: "tree",
		WorktreeRef: "refs/wx/recovery/worktree", CreatedAt: now(), ExpiresAt: FormatTime(time.Now().Add(time.Hour)),
	}
	if err := store.SaveSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	past := FormatTime(time.Now().Add(-time.Hour))
	leased, err := store.LeaseRetainedSnapshot(ctx, Session{
		ID: "next", SlotID: "retained", WorkspaceID: "workspace", ParentSessionID: parent, AgentKind: "codex", TokenHash: HashToken("next"),
	}, past)
	if err != nil || !leased {
		t.Fatalf("lease retained slot: %t, %v", leased, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE snapshots SET expires_at=? WHERE id=?`, past, snapshot.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.QuarantineMissingRecoveryRef(ctx, snapshot.HeadRef); err != nil {
		t.Fatal(err)
	}
	if old, err := store.ExpiredSnapshots(ctx, now()); err != nil || len(old) != 1 || old[0].ID != snapshot.ID {
		t.Fatalf("past snapshot should remain eligible after ref removal: %+v, %v", old, err)
	}
	if err := store.ExpireSessionSnapshots(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if slot, err := store.Slot(ctx, "retained"); err != nil || slot.OwnerSessionID != "next" || slot.State != "LEASED" {
		t.Fatalf("snapshot expiry affected new owner: %+v, %v", slot, err)
	}
}
