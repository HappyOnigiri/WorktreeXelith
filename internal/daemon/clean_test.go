package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/config"
	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

// cleanFixture は clean の対象選定と進行を確かめるための manager・store・workspace を用意する。
// options は補充を有効にするなど、既定の設定を test 側で変えるために使う。
func cleanFixture(t *testing.T, options ...func(*config.Config)) (*Manager, *state.Store, string) {
	t.Helper()
	root := t.TempDir()
	store, err := openTestStoreAtPath(t, filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg := config.Defaults()
	cfg.Storage.WorktreeRoot = filepath.Join(root, "worktrees")
	for _, option := range options {
		option(&cfg)
	}
	manager := testManager(t, cfg, store)
	t.Cleanup(manager.Close)
	repository := discovery.Repository{ID: "repository", MainPath: discoveryPath(filepath.Join(root, "repository")), CommonDir: discoveryPath(filepath.Join(root, "repository", ".git")), DefaultBranch: "main"}
	registered := registerTestWorkspace(t, store, discovery.Workspace{ID: "workspace", Root: discoveryPath(root), Kind: "repository", Repositories: []discovery.Repository{repository}})
	return manager, store, string(registered.ID)
}

// beginCleanWithoutDriver は driver を起動せずに run を登録する。段階ごとの遷移を決定的に確かめる test が使う。
func beginCleanWithoutDriver(t *testing.T, manager *Manager, store *state.Store, all, standby bool, discardOption ...bool) string {
	t.Helper()
	ctx := context.Background()
	candidates, err := store.CleanCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	discard := len(discardOption) > 0 && discardOption[0]
	targets := planCleanTargets(candidates, "", all, standby, discard)
	mode := cleanMode(all, standby)
	if discard {
		mode += "-discard"
	}
	runID, _, err := store.BeginCleanRun(ctx, state.CleanRun{ID: "run", Mode: mode}, targets, cleanWorkspaces(targets, all || standby))
	if err != nil {
		t.Fatal(err)
	}
	return runID
}

// waitCleanTargetState は driver が対象を目的の状態へ進めるまで待つ。
func waitCleanTargetState(t *testing.T, store *state.Store, runID, slotID, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		targets, err := store.CleanTargets(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if targetByID(targets, slotID).State == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("clean target %s did not reach %s", slotID, want)
}

// waitCleanRunDone は run が閉じるまで待つ。
func waitCleanRunDone(t *testing.T, store *state.Store, runID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		run, _, err := store.CleanRunByID(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if run.State == state.CleanRunDone {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("clean run %s did not finish", runID)
}

func targetByID(targets []state.CleanTarget, slotID string) state.CleanTarget {
	for _, target := range targets {
		if target.SlotID == slotID {
			return target
		}
	}
	return state.CleanTarget{}
}

func replyTargets(t *testing.T, reply map[string]any) []state.CleanTarget {
	t.Helper()
	targets, ok := reply["targets"].([]state.CleanTarget)
	if !ok {
		t.Fatalf("reply targets=%v", reply["targets"])
	}
	return targets
}

func TestPlanCleanTargetsSeparatesUnusedInUseAndUnprovableSlots(t *testing.T) {
	candidates := []state.CleanCandidate{
		{SlotID: "standby", SlotState: "READY"},
		{SlotID: "replenishing", SlotState: "PREPARING"},
		{SlotID: "stale", SlotState: "STALE"},
		{SlotID: "archived", SlotState: "SNAPSHOTTED", SessionID: "old", SessionState: "ARCHIVED"},
		{SlotID: "held", SlotState: "QUARANTINED"},
		{SlotID: "active", SlotState: "LEASED", SessionID: "live", SessionState: "ACTIVE"},
		{SlotID: "unbound", SlotState: "UNBOUND", SessionID: "resume", SessionState: "UNBOUND"},
		{SlotID: "dirty-unbound", SlotState: "UNBOUND", SessionID: "resume2", SessionState: "UNBOUND", Repositories: 1},
		{SlotID: "restoring", SlotState: "RESTORING", SessionID: "restore", SessionState: "RESTORING", ParentSnapshots: 1},
		{SlotID: "lost-restore", SlotState: "RESTORING", SessionID: "restore2", SessionState: "RESTORING"},
	}
	normal := planCleanTargets(candidates, "", false, false, false)
	// 待機用 slot は貸出前でも残す。世代遅れの STALE は再利用されないので待機用として扱わない。
	for _, slotID := range []string{"standby", "replenishing"} {
		if got := targetByID(normal, slotID); got.State != cleanTargetSkipped || got.Reason == "" {
			t.Fatalf("standby slot %s in normal mode=%+v", slotID, got)
		}
	}
	if got := targetByID(normal, "stale").State; got != cleanTargetPending {
		t.Fatalf("stale slot state=%s", got)
	}
	if got := targetByID(normal, "archived").State; got != cleanTargetPending {
		t.Fatalf("archived session slot state=%s", got)
	}
	// 隔離slotはretentionの残りを問わず通常のclearでも削除対象にする。
	if got := targetByID(normal, "held").State; got != cleanTargetPending {
		t.Fatalf("quarantined slot state=%s", got)
	}
	if got := targetByID(normal, "active"); got.State != cleanTargetSkipped || got.Reason == "" {
		t.Fatalf("in-use slot in normal mode=%+v", got)
	}
	// --standby は待機用だけを加え、使用中の session には触れない。
	standby := planCleanTargets(candidates, "", false, true, false)
	for _, slotID := range []string{"standby", "replenishing"} {
		if got := targetByID(standby, slotID).State; got != cleanTargetPending {
			t.Fatalf("--standby target %s state=%s", slotID, got)
		}
	}
	if got := targetByID(standby, "active"); got.State != cleanTargetSkipped || got.Reason == "" {
		t.Fatalf("in-use slot in standby mode=%+v", got)
	}
	all := planCleanTargets(candidates, "", true, false, false)
	for _, slotID := range []string{"standby", "replenishing"} {
		if got := targetByID(all, slotID).State; got != cleanTargetPending {
			t.Fatalf("--all target %s state=%s", slotID, got)
		}
	}
	for _, slotID := range []string{"active", "unbound", "restoring"} {
		if got := targetByID(all, slotID).State; got != cleanTargetPending {
			t.Fatalf("--all target %s state=%s", slotID, got)
		}
	}
	for _, slotID := range []string{"dirty-unbound", "lost-restore"} {
		if got := targetByID(all, slotID); got.State != cleanTargetSkipped || got.Reason == "" {
			t.Fatalf("unprovable target %s=%+v", slotID, got)
		}
	}
	if got := targetByID(all, "held").State; got != cleanTargetPending {
		t.Fatalf("--all skipped the quarantined slot: state=%s", got)
	}
	if got := targetByID(standby, "held").State; got != cleanTargetPending {
		t.Fatalf("--standby skipped the quarantined slot: state=%s", got)
	}
}

func TestCleanWorkspacesAndSummaryCountOnlyActionableTargets(t *testing.T) {
	targets := []state.CleanTarget{
		{SlotID: "a", WorkspaceID: "one", State: cleanTargetPending},
		{SlotID: "b", WorkspaceID: "one", State: cleanTargetPending},
		{SlotID: "c", WorkspaceID: "two", State: cleanTargetSkipped},
		{SlotID: "d", State: cleanTargetPending},
	}
	workspaces := cleanWorkspaces(targets, true)
	if len(workspaces) != 1 || workspaces[0] != "one" {
		t.Fatalf("suspended workspaces=%v", workspaces)
	}
	// 待機用 worktree を残すモードは補充も止めない。
	if kept := cleanWorkspaces(targets, false); len(kept) != 0 {
		t.Fatalf("workspaces suspended while standby worktrees are kept=%v", kept)
	}
	summary := cleanSummary(targets)
	if summary["total"] != 4 || summary[cleanTargetPending] != 3 || summary[cleanTargetSkipped] != 1 || summary[cleanTargetDone] != 0 {
		t.Fatalf("summary=%v", summary)
	}
}

func TestCleanDryRunChangesNothing(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "standby", 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	reply, err := manager.Clean(ctx, CleanRequest{Standby: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if reply["dry_run"] != true || reply["state"] != "DRY_RUN" || reply["run_id"] != "" {
		t.Fatalf("dry-run reply=%v", reply)
	}
	targets := replyTargets(t, reply)
	if len(targets) != 1 || targets[0].State != cleanTargetPending {
		t.Fatalf("dry-run targets=%+v", targets)
	}
	if _, found, err := store.ActiveCleanRun(ctx); err != nil || found {
		t.Fatalf("dry run created a clean run: found=%v err=%v", found, err)
	}
	if suspended, err := store.ReplenishSuspended(ctx, workspaceID); err != nil || suspended {
		t.Fatalf("dry run suspended replenishment: %v err=%v", suspended, err)
	}
	stored, err := store.Slot(ctx, "standby")
	if err != nil || stored.State != "READY" {
		t.Fatalf("dry run changed slot state=%+v err=%v", stored, err)
	}
}

func TestCleanKeepsStandbyWorktreesUntilTheyAreAskedFor(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "standby", 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	reply, err := manager.Clean(ctx, CleanRequest{})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := reply["run_id"].(string)
	targets := replyTargets(t, reply)
	if len(targets) != 1 || targets[0].State != cleanTargetSkipped || targets[0].Reason == "" {
		t.Fatalf("standby target in normal mode=%+v", targets)
	}
	waitCleanRunDone(t, store, runID)
	stored, err := store.Slot(ctx, "standby")
	if err != nil || stored.State != "READY" {
		t.Fatalf("standby slot after a normal clean=%+v err=%v", stored, err)
	}
	// 待機用 worktree を残す以上、補充も止めない。
	if suspended, err := store.ReplenishSuspended(ctx, workspaceID); err != nil || suspended {
		t.Fatalf("normal clean suspended replenishment: %v err=%v", suspended, err)
	}
}

func TestCleanRemovesUnusedStandbyAndFinishesTheRun(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "standby", 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	reply, err := manager.Clean(ctx, CleanRequest{Standby: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := reply["run_id"].(string)
	if runID == "" {
		t.Fatalf("accepted reply=%v", reply)
	}
	if suspended, err := store.ReplenishSuspended(ctx, workspaceID); err != nil || !suspended {
		t.Fatalf("replenishment was not suspended: %v err=%v", suspended, err)
	}
	waitCleanTargetState(t, store, runID, "standby", cleanTargetRemoving)
	stored, err := store.Slot(ctx, "standby")
	if err != nil || stored.State != "REMOVING" {
		t.Fatalf("slot after scheduling=%+v err=%v", stored, err)
	}
	// 削除ジョブの完了だけを監視し、worker を占有したまま待たないことを確かめる。
	if _, err := store.FinishRemoval(ctx, "standby"); err != nil {
		t.Fatal(err)
	}
	waitCleanTargetState(t, store, runID, "standby", cleanTargetDone)
	waitCleanRunDone(t, store, runID)
	// --replenish を付けない限り、補充停止は run の完了では解除せず、次に貸出・resume が成功するまで残る。
	if suspended, err := store.ReplenishSuspended(ctx, workspaceID); err != nil || !suspended {
		t.Fatalf("replenishment resumed too early: %v err=%v", suspended, err)
	}
	manager.resumeReplenish(ctx, workspaceID)
	if suspended, err := store.ReplenishSuspended(ctx, workspaceID); err != nil || suspended {
		t.Fatalf("replenishment stayed suspended: %v err=%v", suspended, err)
	}
}

// quarantinedCleanFixture は実体を持つ隔離 slot を 1 件だけ置く。retention は既定の 24 時間のままにして、
// clear が GC の待ち時間を飛ばすことを確かめられるようにする。
func quarantinedCleanFixture(t *testing.T) (*Manager, *state.Store, state.Slot) {
	t.Helper()
	manager, store, workspaceID := cleanFixture(t)
	slot := testSlot(t, manager, workspaceID, "held", 1, "READY")
	if _, err := store.CreateStandby(context.Background(), slot, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSlotState(context.Background(), "held", []string{"READY"}, "QUARANTINED", "TEST"); err != nil {
		t.Fatal(err)
	}
	return manager, store, slot
}

func TestCleanDeletesQuarantinedSlotWithoutWaitingRetention(t *testing.T) {
	manager, store, _ := quarantinedCleanFixture(t)
	ctx := context.Background()
	// retention を過ぎていないので GC は候補にしない。clear だけが消せることを先に確かめる。
	candidates, err := store.QuarantinedGCCandidates(ctx, state.FormatTime(time.Now().Add(-manager.Config().Retention.Quarantined.Duration)))
	if err != nil || len(candidates) != 0 {
		t.Fatalf("gc candidates=%+v err=%v", candidates, err)
	}
	reply, err := manager.Clean(ctx, CleanRequest{})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := reply["run_id"].(string)
	waitCleanTargetState(t, store, runID, "held", cleanTargetRemoving)
	scheduled, err := store.Slot(ctx, "held")
	if err != nil || scheduled.State != "REMOVING" {
		t.Fatalf("quarantined slot after scheduling=%+v err=%v", scheduled, err)
	}
	// 削除ジョブの完了だけを監視し、worker を占有したまま待たないことを確かめる。
	if _, err := store.FinishRemoval(ctx, "held"); err != nil {
		t.Fatal(err)
	}
	waitCleanTargetState(t, store, runID, "held", cleanTargetDone)
	waitCleanRunDone(t, store, runID)
	stored, err := store.Slot(ctx, "held")
	if err != nil || stored.State != "ARCHIVED" {
		t.Fatalf("quarantined slot=%+v err=%v", stored, err)
	}
}

func TestCleanKeepsQuarantinedSlotWhoseOwnershipCannotBeProven(t *testing.T) {
	manager, store, slot := quarantinedCleanFixture(t)
	ctx := context.Background()
	reply, err := manager.Clean(ctx, CleanRequest{All: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := reply["run_id"].(string)
	waitCleanTargetState(t, store, runID, "held", cleanTargetRemoving)
	// REMOVE が所有権を証明できなかったときと同じ遷移を起こす。実体を消すのは証明を通った後だけなので worktree は残る。
	manager.quarantineOwnershipFailure("held", []string{"REMOVING"}, state.ErrOwnership)
	waitCleanTargetState(t, store, runID, "held", cleanTargetQuarantined)
	waitCleanRunDone(t, store, runID)
	targets, err := store.CleanTargets(ctx, runID)
	if err != nil || len(targets) != 1 || targets[0].Reason == "" {
		t.Fatalf("quarantined target=%+v err=%v", targets, err)
	}
	stored, err := store.Slot(ctx, "held")
	if err != nil || stored.State != "QUARANTINED" {
		t.Fatalf("quarantined slot changed=%+v err=%v", stored, err)
	}
	if _, err := os.Lstat(slot.Path); err != nil {
		t.Fatalf("worktree %s was deleted without an ownership proof: err=%v", slot.Path, err)
	}
}

func TestCleanAllRequestsTerminationAndTimesOutWithoutKilling(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "leased", 1, "LEASED")
	session := state.Session{ID: "leased", WorkspaceID: workspaceID, SlotID: "leased", State: "ACTIVE", AgentKind: "codex", TokenHash: state.HashToken("token")}
	if _, err := store.CreateSlotSession(ctx, slot, nil, session, ""); err != nil {
		t.Fatal(err)
	}
	// 通常モードは使用中の session に触れない。
	normal, err := manager.Clean(ctx, CleanRequest{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := targetByID(replyTargets(t, normal), "leased").State; got != cleanTargetSkipped {
		t.Fatalf("normal mode target state=%s", got)
	}
	runID := beginCleanWithoutDriver(t, manager, store, true, false)
	waiting := map[string]time.Time{}
	if _, err := manager.advanceClean(ctx, runID, waiting); err != nil {
		t.Fatal(err)
	}
	targets, err := store.CleanTargets(ctx, runID)
	if err != nil || targetByID(targets, "leased").State != cleanTargetTerminating {
		t.Fatalf("targets after termination request=%+v err=%v", targets, err)
	}
	request, found, err := store.PendingTermination(ctx, "leased")
	if err != nil || !found {
		t.Fatalf("pending termination: found=%v err=%v", found, err)
	}
	// heartbeat と agent 登録の応答は、その要求をそのまま client へ渡す。
	heartbeat := manager.terminationReply(ctx, "leased", map[string]any{"ok": true})
	terminate, ok := heartbeat["terminate"].(map[string]any)
	if !ok || terminate["request_id"] != request.RequestID {
		t.Fatalf("heartbeat reply=%v", heartbeat)
	}
	// 期限を過ぎても停止を確認できない対象は失敗として閉じ、session と slot はそのまま残す。
	expired := targetByID(targets, "leased")
	expired.TerminateDeadline = state.FormatTime(time.Now().Add(-time.Second))
	run, _, err := store.CleanRunByID(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	manager.advanceTerminating(ctx, run, expired)
	targets, err = store.CleanTargets(ctx, runID)
	if err != nil || targetByID(targets, "leased").State != cleanTargetFailed {
		t.Fatalf("targets after timeout=%+v err=%v", targets, err)
	}
	if _, found, err := store.PendingTermination(ctx, "leased"); err != nil || found {
		t.Fatalf("timed-out request still pending: found=%v err=%v", found, err)
	}
	stored, err := store.Slot(ctx, "leased")
	if err != nil || stored.State != "LEASED" {
		t.Fatalf("timed-out slot=%+v err=%v", stored, err)
	}
}

func TestConfirmTerminationReleasesThroughTheNormalPath(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "leased", 1, "LEASED")
	session := state.Session{ID: "leased", WorkspaceID: workspaceID, SlotID: "leased", State: "ACTIVE", AgentKind: "codex", TokenHash: state.HashToken("token")}
	if _, err := store.CreateSlotSession(ctx, slot, nil, session, ""); err != nil {
		t.Fatal(err)
	}
	runID := beginCleanWithoutDriver(t, manager, store, true, false)
	waiting := map[string]time.Time{}
	if _, err := manager.advanceClean(ctx, runID, waiting); err != nil {
		t.Fatal(err)
	}
	request, _, err := store.PendingTermination(ctx, "leased")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.ConfirmTermination(ctx, "leased", "wrong-token", request.RequestID); err == nil {
		t.Fatal("a caller without the session token confirmed the termination")
	}
	if err := manager.ConfirmTermination(ctx, "leased", "token", request.RequestID); err != nil {
		t.Fatal(err)
	}
	released, err := store.SessionByID(ctx, "leased")
	if err != nil || released.State != "RELEASING" {
		t.Fatalf("session after confirmation=%+v err=%v", released, err)
	}
	stored, err := store.Slot(ctx, "leased")
	if err != nil || stored.State != "DRAINING" {
		t.Fatalf("slot after confirmation=%+v err=%v", stored, err)
	}
	if _, err := manager.advanceClean(ctx, runID, waiting); err != nil {
		t.Fatal(err)
	}
	targets, err := store.CleanTargets(ctx, runID)
	if err != nil || targetByID(targets, "leased").State != cleanTargetSaving {
		t.Fatalf("targets after confirmation=%+v err=%v", targets, err)
	}
}

func TestCleanWaitsForABusySlotAndGivesUpAtTheBoundaryLimit(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "busy", 1, "PREPARING")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	runID := beginCleanWithoutDriver(t, manager, store, false, true)
	waiting := map[string]time.Time{}
	for range 2 {
		if done, err := manager.advanceClean(ctx, runID, waiting); err != nil || done {
			t.Fatalf("run closed while a slot was still preparing: done=%v err=%v", done, err)
		}
	}
	targets, err := store.CleanTargets(ctx, runID)
	if err != nil || targetByID(targets, "busy").State != cleanTargetPending {
		t.Fatalf("targets while preparing=%+v err=%v", targets, err)
	}
	waiting["busy"] = time.Now().Add(-cleanBoundaryWait - time.Second)
	done, err := manager.advanceClean(ctx, runID, waiting)
	if err != nil || !done {
		t.Fatalf("run after the boundary limit: done=%v err=%v", done, err)
	}
	targets, err = store.CleanTargets(ctx, runID)
	if err != nil || targetByID(targets, "busy").State != cleanTargetFailed {
		t.Fatalf("targets after the boundary limit=%+v err=%v", targets, err)
	}
}

// 待機時間が上限と一致した時点は期限切れとして扱い、無期限待機へ戻さない。
func TestCleanWaitForBoundaryExpiresAtExactLimit(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "busy", 1, "PREPARING")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	fixedNow := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	manager.now = func() time.Time { return fixedNow }
	runID := beginCleanWithoutDriver(t, manager, store, false, true)
	waiting := map[string]time.Time{"busy": fixedNow.Add(-cleanBoundaryWait)}
	done, err := manager.advanceClean(ctx, runID, waiting)
	if err != nil || !done {
		t.Fatalf("run at the boundary: done=%v err=%v", done, err)
	}
	targets, err := store.CleanTargets(ctx, runID)
	if err != nil || targetByID(targets, "busy").State != cleanTargetFailed {
		t.Fatalf("targets at the boundary=%+v err=%v", targets, err)
	}
}

func TestCleanRunRefusesNewLeasesAndRejoinsInsteadOfDuplicating(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "standby", 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	first, err := manager.Clean(ctx, CleanRequest{Standby: true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Clean(ctx, CleanRequest{Standby: true})
	if err != nil {
		t.Fatal(err)
	}
	if first["run_id"] != second["run_id"] {
		t.Fatalf("rerun created a second run: %v then %v", first["run_id"], second["run_id"])
	}
	// 待機用 worktree を含めるかは mode の一部なので、対象の違う再実行は合流させない。
	for _, conflicting := range []struct{ all, standby bool }{{all: true}, {}} {
		if _, err := manager.Clean(ctx, CleanRequest{All: conflicting.all, Standby: conflicting.standby}); !IsCleanConflict(err) {
			t.Fatalf("mode conflict for all=%v standby=%v err=%v", conflicting.all, conflicting.standby, err)
		}
	}
	newSlot := testSlot(t, manager, workspaceID, "fresh", 1, "PREPARING")
	newSession := state.Session{ID: "fresh", WorkspaceID: workspaceID, SlotID: "fresh", State: "STARTING", AgentKind: "codex", TokenHash: state.HashToken("token")}
	_, err = store.CreateSlotSession(ctx, newSlot, nil, newSession, "PREPARE")
	if !IsCleanConflict(err) || !errors.Is(err, state.ErrCleanInProgress) {
		t.Fatalf("lease during clean err=%v", err)
	}
}

// workspace を指定した clear は、他の workspace と帰属を確定できない slot を対象一覧にも載せない。
// SKIPPED で並べると、利用者が指定していない範囲の slot が結果と件数に混ざる。
func TestPlanCleanTargetsLimitsTheScopeToTheNamedWorkspace(t *testing.T) {
	t.Parallel()
	candidates := []state.CleanCandidate{
		{SlotID: "mine", WorkspaceID: "workspace", SlotState: "READY"},
		{SlotID: "other", WorkspaceID: "another", SlotState: "READY"},
		{SlotID: "unbound", SlotState: "UNBOUND", SessionID: "resume", SessionState: "UNBOUND"},
	}
	targets := planCleanTargets(candidates, "workspace", false, true, false)
	if len(targets) != 1 || targets[0].SlotID != "mine" || targets[0].State != cleanTargetPending {
		t.Fatalf("scoped targets=%+v", targets)
	}
	// 範囲を指定しない clear は従来どおり帰属未確定の候補も拾う。
	if all := planCleanTargets(candidates, "", false, true, false); len(all) != 3 {
		t.Fatalf("unscoped targets=%+v", all)
	}
}

// 打ち間違えた path で「対象なし」とだけ返さないよう、dry-run でも path を先に検証する。
func TestCleanRejectsAnUnregisteredWorkspacePathEvenInDryRun(t *testing.T) {
	manager, _, _ := cleanFixture(t)
	if _, err := manager.Clean(context.Background(), CleanRequest{Path: filepath.Join(t.TempDir(), "missing"), DryRun: true}); err == nil {
		t.Fatal("an unregistered workspace path was accepted")
	}
}

func TestCleanStatusReportsAcceptedRunAndResumesAfterRestart(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "standby", 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	reply, err := manager.Clean(ctx, CleanRequest{Standby: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := reply["run_id"].(string)
	status, err := manager.CleanStatus(ctx, runID)
	if err != nil || status["run_id"] != runID || status["state"] != state.CleanRunRunning {
		t.Fatalf("status=%v err=%v", status, err)
	}
	if _, err := manager.CleanStatus(ctx, "missing"); err == nil {
		t.Fatal("status for an unknown run succeeded")
	}
	// 再起動後も同じ run を再開する。driver は run ごとに 1 つだけ立ち上がる。
	manager.resumeCleanRuns(ctx)
	manager.mu.RLock()
	driving := manager.cleanDrivers[runID]
	manager.mu.RUnlock()
	if !driving {
		t.Fatal("resumed clean run has no driver")
	}
}

func TestReplenishSuspensionStopsStandbyCreation(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	if _, _, err := store.BeginCleanRun(ctx, state.CleanRun{ID: "run", Mode: "normal"}, nil, []string{workspaceID}); err != nil {
		t.Fatal(err)
	}
	workspaceRecord, err := store.Workspace(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.ensureStandby(ctx, workspaceRecord); err != nil {
		t.Fatal(err)
	}
	if count := store.StandbyCount(ctx, workspaceID); count != 0 {
		t.Fatalf("standby slots created while replenishment was suspended: %d", count)
	}
}

func TestCleanDiscardRecoversUnboundAndLeavesUnregisteredPaths(t *testing.T) {
	manager, store, _ := cleanFixture(t)
	ctx := t.Context()
	root := manager.Config().Storage.WorktreeRoot
	path := filepath.Join(root, "_unbound", "legacy")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	slot := slotAtPath(t, manager, "", "legacy", path, 1, "QUARANTINED")
	if _, err := store.CreateSlotSession(ctx, slot, nil, state.Session{ID: "legacy", SlotID: "legacy", State: "EXPIRED", AgentKind: "codex", TokenHash: state.HashToken("legacy")}, ""); err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(root, "_unbound", "unknown")
	if err := os.MkdirAll(unknown, 0o700); err != nil {
		t.Fatal(err)
	}
	reply, err := manager.Clean(ctx, CleanRequest{Discard: true})
	if err != nil {
		t.Fatal(err)
	}
	if reply["mode"] != "normal-discard" {
		t.Fatalf("mode=%v", reply["mode"])
	}
	runID := reply["run_id"].(string)
	waitCleanTargetState(t, store, runID, slot.ID, cleanTargetRemoving)
	stored, err := store.Slot(ctx, slot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.removeRegisteredSlot(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinishRemoval(ctx, slot.ID); err != nil {
		t.Fatal(err)
	}
	waitCleanRunDone(t, store, runID)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("registered path remains: %v", err)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatalf("unregistered path changed: %v", err)
	}
}

// --discard の clean は detached lease を返却と同じ transaction で削除へ載せ、保存待ちを経ない。
// SNAPSHOT を積んでから取り消す経路では、保存が走り出した slot が削除されずに残る。
func TestCleanDiscardRemovesDetachedLeaseWithoutSnapshot(t *testing.T) {
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "detached", 1, "LEASED")
	session := state.Session{ID: "detached", WorkspaceID: workspaceID, SlotID: "detached", State: "ACTIVE", AgentKind: "wx-path", LeaseKind: state.LeaseKindPath, TokenHash: state.HashToken("token")}
	if _, err := store.CreateSlotSession(ctx, slot, nil, session, ""); err != nil {
		t.Fatal(err)
	}
	runID := beginCleanWithoutDriver(t, manager, store, true, false, true)
	if _, err := manager.advanceClean(ctx, runID, map[string]time.Time{}); err != nil {
		t.Fatal(err)
	}
	targets, err := store.CleanTargets(ctx, runID)
	if err != nil || targetByID(targets, slot.ID).State != cleanTargetRemoving {
		t.Fatalf("discarded target=%+v err=%v", targets, err)
	}
	stored, err := store.Slot(ctx, slot.ID)
	if err != nil || stored.State != "REMOVING" {
		t.Fatalf("slot=%+v err=%v", stored, err)
	}
	released, err := store.SessionByID(ctx, session.ID)
	if err != nil || released.State != "EXPIRED" {
		t.Fatalf("session=%+v err=%v", released, err)
	}
	jobs, err := store.RecoverJobs(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	removals := 0
	for _, job := range jobs {
		if job.SlotID != slot.ID {
			continue
		}
		if job.Kind != "REMOVE" {
			t.Fatalf("discarded lease scheduled a %s job", job.Kind)
		}
		removals++
	}
	if removals != 1 {
		t.Fatalf("remove jobs=%d, want 1", removals)
	}
}

// wx new の貸出は停止させる相手がいないため、--all 無しの skip 理由で wx release を案内する。
// プロセスに随伴する shell 貸出と agent 起動は従来どおり --all を案内する。
func TestPlanCleanTargetsGuideDetachedLeasesToRelease(t *testing.T) {
	targets := planCleanTargets([]state.CleanCandidate{
		{SlotID: "detached", SlotState: "LEASED", SessionID: "path-lease", SessionState: "ACTIVE", LeaseKind: state.LeaseKindPath},
		{SlotID: "shell", SlotState: "LEASED", SessionID: "shell-lease", SessionState: "ACTIVE", LeaseKind: state.LeaseKindShell},
		{SlotID: "agent", SlotState: "LEASED", SessionID: "agent-session", SessionState: "ACTIVE", LeaseKind: state.LeaseKindAgent},
	}, "", false, false, false)
	if got := targetByID(targets, "detached"); got.State != cleanTargetSkipped || !strings.Contains(got.Reason, "wx release path-lease") {
		t.Fatalf("detached lease target=%+v", got)
	}
	for _, slotID := range []string{"shell", "agent"} {
		if got := targetByID(targets, slotID); got.State != cleanTargetSkipped || !strings.Contains(got.Reason, "--all") {
			t.Fatalf("%s target=%+v, want the --all guidance", slotID, got)
		}
	}
	// --all では貸出も対象に入る。
	all := planCleanTargets([]state.CleanCandidate{
		{SlotID: "detached", SlotState: "LEASED", SessionID: "path-lease", SessionState: "ACTIVE", LeaseKind: state.LeaseKindPath},
	}, "", true, false, false)
	if got := targetByID(all, "detached").State; got != cleanTargetPending {
		t.Fatalf("--all detached lease state=%s", got)
	}
}

// detachedLease は agent 起動と生きたプロセスを持つ貸出を除き、
// 終了要求の宛先がない貸出だけを見分ける。
func TestDetachedLeaseIdentifiesLeasesWithoutALiveProcess(t *testing.T) {
	t.Parallel()
	f := manualManagerFixture(t)
	ctx := context.Background()
	for name, test := range map[string]struct {
		kind string
		pid  int
		want bool
	}{
		"path lease":     {kind: state.LeaseKindPath, want: true},
		"released shell": {kind: state.LeaseKindShell, want: true},
		"live shell":     {kind: state.LeaseKindShell, pid: os.Getpid()},
		"agent session":  {kind: state.LeaseKindAgent},
	} {
		t.Run(name, func(t *testing.T) {
			id := strings.ReplaceAll(name, " ", "-")
			session := state.Session{ID: id, SlotID: id, State: "ACTIVE", AgentKind: "codex", LeaseKind: test.kind, ClientPID: test.pid, TokenHash: state.HashToken("token")}
			if _, err := f.Store.CreateSlotSession(ctx, testSlotRow(t, f.Manager, "", id, 0, "LEASED"), nil, session, ""); err != nil {
				t.Fatal(err)
			}
			if got := f.Manager.detachedLease(ctx, id); got != test.want {
				t.Fatalf("detachedLease(%s)=%v, want %v", name, got, test.want)
			}
		})
	}
	if f.Manager.detachedLease(ctx, "") || f.Manager.detachedLease(ctx, "missing") {
		t.Fatal("detachedLease accepted an empty or unknown session")
	}
}

// 終了要求が期限切れで閉じた後に clear --all を再実行すると、新しい要求が session へ渡ることを確かめる。
func TestCleanReissuesTerminationAfterTimedOutRun(t *testing.T) {
	t.Parallel()
	manager, store, workspaceID := cleanFixture(t)
	ctx := context.Background()
	slot := testSlot(t, manager, workspaceID, "termination-retry", 1, "LEASED")
	session := state.Session{ID: "termination-retry-session", WorkspaceID: workspaceID, SlotID: slot.ID, State: "ACTIVE", AgentKind: "codex", TokenHash: state.HashToken("token")}
	if _, err := store.CreateSlotSession(ctx, slot, nil, session, ""); err != nil {
		t.Fatal(err)
	}
	target := state.CleanTarget{SlotID: slot.ID, WorkspaceID: workspaceID, SessionID: session.ID, Path: slot.Path, State: cleanTargetPending}
	runs := []string{"clean-run-a", "clean-run-b"}
	requests := make([]string, 0, len(runs))
	for _, runID := range runs {
		if _, _, err := store.BeginCleanRun(ctx, state.CleanRun{ID: runID, Mode: "all"}, []state.CleanTarget{target}, []string{workspaceID}); err != nil {
			t.Fatal(err)
		}
		targets, err := store.CleanTargets(ctx, runID)
		if err != nil || len(targets) != 1 {
			t.Fatalf("targets=%+v err=%v", targets, err)
		}
		manager.advancePending(ctx, state.CleanRun{ID: runID, Mode: "all"}, targets[0], map[string]time.Time{})
		stored, err := store.CleanTargets(ctx, runID)
		if err != nil || len(stored) != 1 || stored[0].State != cleanTargetTerminating {
			t.Fatalf("targets=%+v err=%v", stored, err)
		}
		request, found, err := store.PendingTermination(ctx, session.ID)
		if err != nil || !found {
			t.Fatalf("run %s left no pending termination request: found=%v err=%v", runID, found, err)
		}
		if request.Deadline != stored[0].TerminateDeadline {
			t.Fatalf("run %s deadline=%q target=%q", runID, request.Deadline, stored[0].TerminateDeadline)
		}
		requests = append(requests, request.RequestID)
		// 応答が無いまま期限切れになった run を閉じ、session は ACTIVE のまま次の実行へ残す。
		manager.closePendingTermination(ctx, session.ID, "TIMED_OUT")
		if err := store.SetCleanTargetState(ctx, runID, slot.ID, []string{cleanTargetTerminating}, cleanTargetFailed, "timed out"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.FinishCleanRun(ctx, runID); err != nil {
			t.Fatal(err)
		}
	}
	if requests[0] == requests[1] {
		t.Fatalf("the second run reused termination request %s instead of issuing a new one", requests[0])
	}
}

// clear の受付後に保存が失敗して隔離された slot は、作業を保存できていないので --discard 無しでは削除しない。
// 使用中の session を --all で止めた場合と、受付時点で返却の途中だった場合の両方を確かめる。
func TestCleanKeepsSlotQuarantinedWhileSaving(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		all      bool
		released bool
	}{
		{name: "in use when accepted", all: true},
		{name: "releasing when accepted", released: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			manager, store, workspaceID := cleanFixture(t)
			ctx := context.Background()
			slot := testSlot(t, manager, workspaceID, "saving", 1, "LEASED")
			session := state.Session{ID: "saving", WorkspaceID: workspaceID, SlotID: slot.ID, State: "ACTIVE", AgentKind: "codex", TokenHash: state.HashToken("token")}
			if _, err := store.CreateSlotSession(ctx, slot, nil, session, ""); err != nil {
				t.Fatal(err)
			}
			release := func() {
				t.Helper()
				if _, changed, err := store.Release(ctx, session.ID, workspaceID, slot.ID); err != nil || !changed {
					t.Fatalf("release changed=%v err=%v", changed, err)
				}
			}
			advance := func(want string) {
				t.Helper()
				if _, err := manager.advanceClean(ctx, "run", map[string]time.Time{}); err != nil {
					t.Fatal(err)
				}
				targets, err := store.CleanTargets(ctx, "run")
				if err != nil || targetByID(targets, slot.ID).State != want {
					t.Fatalf("targets=%+v err=%v, want %s", targets, err, want)
				}
			}
			if tt.released {
				release()
			}
			beginCleanWithoutDriver(t, manager, store, tt.all, false)
			if !tt.released {
				advance(cleanTargetTerminating)
				release()
				advance(cleanTargetSaving)
			}
			if err := store.SetSlotState(ctx, slot.ID, []string{"DRAINING"}, "QUARANTINED", "SNAPSHOT_FAILED"); err != nil {
				t.Fatal(err)
			}
			advance(cleanTargetQuarantined)
			stored, err := store.Slot(ctx, slot.ID)
			if err != nil || stored.State != "QUARANTINED" {
				t.Fatalf("slot=%+v err=%v, want the unsaved worktree kept", stored, err)
			}
			jobs, err := store.RecoverJobs(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, job := range jobs {
				if job.SlotID == slot.ID && job.Kind == "REMOVE" {
					t.Fatalf("clear scheduled the removal of unsaved work: %+v", job)
				}
			}
		})
	}
}

// doctor は隔離 slot の解放手段に wx clear を案内するので、owner session が残っていても clear で消せる。
// agent が動いている間だけは残し、待たせずに理由を返す。
func TestCleanDeletesQuarantinedSlotWithEndedOwner(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		pid  int
		want string
	}{
		{name: "ended", want: cleanTargetRemoving},
		{name: "agent running", pid: os.Getpid(), want: cleanTargetQuarantined},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manager, store, workspaceID := cleanFixture(t)
			ctx := context.Background()
			slot := testSlot(t, manager, workspaceID, "held", 1, "LEASED")
			session := state.Session{ID: "held", WorkspaceID: workspaceID, SlotID: "held", State: "ACTIVE", AgentKind: "codex", TokenHash: state.HashToken("token")}
			if _, err := store.CreateSlotSession(ctx, slot, nil, session, ""); err != nil {
				t.Fatal(err)
			}
			if tt.pid != 0 {
				if err := store.RegisterAgentProcess(ctx, "held", "token", tt.pid); err != nil {
					t.Fatal(err)
				}
			}
			if _, changed, err := store.Release(ctx, "held", workspaceID, "held"); err != nil || !changed {
				t.Fatalf("release changed=%v err=%v", changed, err)
			}
			if err := store.SetSlotState(ctx, "held", []string{"DRAINING"}, "QUARANTINED", "SNAPSHOT_FAILED"); err != nil {
				t.Fatal(err)
			}
			runID := beginCleanWithoutDriver(t, manager, store, false, false)
			if _, err := manager.advanceClean(ctx, runID, map[string]time.Time{}); err != nil {
				t.Fatal(err)
			}
			targets, err := store.CleanTargets(ctx, runID)
			if err != nil || targetByID(targets, "held").State != tt.want {
				t.Fatalf("targets=%+v err=%v, want %s", targets, err, tt.want)
			}
		})
	}
}
