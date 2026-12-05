package state

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestReserveForkSlotRechecksSource(t *testing.T) {
	t.Parallel()
	store := openTestStore(t)
	seedWorkspace(t, store)
	ctx := context.Background()
	createAgentBindSession(t, store, "source", "claude")
	if _, err := store.db.ExecContext(ctx, `UPDATE sessions SET workspace_id='workspace' WHERE id='source'`); err != nil {
		t.Fatal(err)
	}
	source := ForkSource{SessionID: "source", Agent: "claude"}
	slot := Slot{ID: "fork", WorkspaceID: "workspace", Generation: 1, RootID: testRootID, RelPath: "workspace/fork", OwnerSessionID: "fork"}

	if err := store.ReserveForkSlot(ctx, slot, source); !errors.Is(err, ErrForkSourceUnbound) {
		t.Fatalf("reservation before native binding: %v", err)
	}
	bindAgentSessionForTest(t, store, source.SessionID, "before-clear")
	source.AgentSessionID = "before-clear"
	if _, err := store.ForkWorkspaceID(ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindAgentSessionFromHook(ctx, source.SessionID, "after-clear", "clear"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveForkSlot(ctx, slot, source); !errors.Is(err, ErrForkSourceChanged) {
		t.Fatalf("reservation after native ID change: %v", err)
	}
	source.AgentSessionID = "after-clear"
	if _, err := store.db.ExecContext(ctx, `UPDATE sessions SET state='RELEASING' WHERE id='source'`); err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveForkSlot(ctx, slot, source); !errors.Is(err, ErrForkSourceReleased) {
		t.Fatalf("reservation after release: %v", err)
	}
	if _, err := store.Slot(ctx, slot.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed fork left a slot row: %v", err)
	}
}
