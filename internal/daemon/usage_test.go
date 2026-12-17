package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/archive"
	"github.com/HappyOnigiri/WorktreeX/internal/config"
	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
	"github.com/HappyOnigiri/WorktreeX/internal/workspace"
)

type reportedRootUsage struct {
	Path           string `json:"path"`
	Bytes          int64  `json:"bytes"`
	AllocatedBytes int64  `json:"allocated_bytes"`
	Measurement    string `json:"measurement"`
	MeasuredAt     string `json:"measured_at"`
}

func TestMergeSlotSharedFileCacheReplacesOnlyMeasuredSlot(t *testing.T) {
	t.Parallel()
	previous := workspace.SharedFileCache{
		"workspace/slot/repo/file":  {Shared: true},
		"workspace/slot2/repo/file": {Shared: true},
	}
	measured := workspace.SharedFileCache{"workspace/slot/repo/new": {Shared: false}}
	merged := mergeSlotSharedFileCache(previous, measured, "workspace/slot")
	if _, stale := merged["workspace/slot/repo/file"]; stale {
		t.Fatalf("stale measured-slot entry survived: %+v", merged)
	}
	if got, kept := merged["workspace/slot/repo/new"]; !kept || got.Shared {
		t.Fatalf("measured entry missing or changed: %+v", merged)
	}
	if _, kept := merged["workspace/slot2/repo/file"]; !kept {
		t.Fatalf("other-slot entry was removed: %+v", merged)
	}
}

func TestSlotUsageErrorLoggingSkipsCanceledContext(t *testing.T) {
	t.Parallel()
	if !slotUsageErrorShouldBeLogged(context.Background()) {
		t.Fatal("an active measurement was treated as canceled")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if slotUsageErrorShouldBeLogged(canceled) {
		t.Fatal("a canceled measurement would be logged as a warning")
	}
}

func statusRootUsage(t *testing.T, manager *Manager, root string) reportedRootUsage {
	t.Helper()
	status, err := manager.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(status["worktree_roots"])
	if err != nil {
		t.Fatal(err)
	}
	var reported []reportedRootUsage
	if err := json.Unmarshal(encoded, &reported); err != nil {
		t.Fatal(err)
	}
	for _, item := range reported {
		if filepath.Clean(item.Path) == filepath.Clean(root) {
			return item
		}
	}
	t.Fatalf("root %s is missing from worktree_roots=%s", root, encoded)
	return reportedRootUsage{}
}

// Status は root 配下を walk せず lifecycle が測った値を返す。要求のたびに測ると総ファイル数に比例して遅くなるため、
// 未測定は pending として数値を出さず、測定後は cache の値と測定時刻を返すことを検査する。
func TestStatusReportsCachedRootUsageInsteadOfMeasuringPerRequest(t *testing.T) {
	t.Parallel()
	_, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	slotRoot := filepath.Join(root, string(workspaceRecord.ID), "slot")
	if _, _, err := manager.createSlotRoot(slotRoot, slotRoot); err != nil {
		t.Fatalf("create slot root: %v", err)
	}

	if _, err := store.CreateStandby(t.Context(), slotAtPath(t, manager, string(workspaceRecord.ID), "slot", slotRoot, 1, "READY"), nil); err != nil {
		t.Fatal(err)
	}
	pending := statusRootUsage(t, manager, root)
	if pending.Measurement != rootUsagePendingMeasurement || pending.MeasuredAt != "" || pending.AllocatedBytes != 0 {
		t.Fatalf("unmeasured root usage=%+v", pending)
	}

	if err := os.WriteFile(filepath.Join(slotRoot, "payload"), make([]byte, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.measureRootUsage(t.Context())
	measured := statusRootUsage(t, manager, root)
	if measured.Measurement != rootUsageMeasurement || measured.MeasuredAt == "" {
		t.Fatalf("measured root usage=%+v", measured)
	}
	if measured.Bytes < 8192 || measured.AllocatedBytes < 8192 {
		t.Fatalf("measured root usage did not account for the slot payload: %+v", measured)
	}

	// 追加分は次の測定まで反映されない。ここが変わるなら Status が要求経路で walk している。
	if err := os.WriteFile(filepath.Join(slotRoot, "second"), make([]byte, 65536), 0o600); err != nil {
		t.Fatal(err)
	}
	again := statusRootUsage(t, manager, root)
	if again != measured {
		t.Fatalf("Status re-measured root usage: before=%+v after=%+v", measured, again)
	}

	manager.measureRootUsage(t.Context())
	refreshed := statusRootUsage(t, manager, root)
	if refreshed.AllocatedBytes <= measured.AllocatedBytes {
		t.Fatalf("re-measurement did not pick up the new file: before=%+v after=%+v", measured, refreshed)
	}
}

// 測定を打ち切った回は cache を据え置き、部分的な値で既存の測定結果を壊さない。
func TestMeasureRootUsageKeepsPreviousSampleWhenCanceled(t *testing.T) {
	t.Parallel()
	_, manager, _, _, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	manager.measureRootUsage(t.Context())
	measured := statusRootUsage(t, manager, root)
	if measured.Measurement != rootUsageMeasurement {
		t.Fatalf("root usage was not measured: %+v", measured)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	manager.measureRootUsage(canceled)
	if after := statusRootUsage(t, manager, root); after != measured {
		t.Fatalf("canceled measurement replaced the cached sample: before=%+v after=%+v", measured, after)
	}
}

func TestMeasureSlotUsageRecordsThePreparedSlotAlone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store, err := openTestStoreAtPath(t, filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.Defaults()
	cfg.Storage.WorktreeRoot = filepath.Join(root, "worktrees")
	manager := testManager(t, cfg, store)
	defer manager.Close()
	ctx := context.Background()

	mainPath := filepath.Join(root, "repository")
	if err := os.MkdirAll(mainPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainPath, "file"), []byte("main content"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := discovery.Workspace{ID: "workspace", Root: discoveryPath(root), Kind: "repository", Repositories: []discovery.Repository{
		{ID: "repository", MainPath: discoveryPath(mainPath), CommonDir: discoveryPath(filepath.Join(mainPath, ".git")), DefaultBranch: "main"},
	}}
	registered, _, err := store.UpsertWorkspaceGeneration(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	workspaceID := string(registered.ID)
	slot := testSlot(t, manager, workspaceID, "slot", 1, "LEASED")
	worktree := filepath.Join(slot.Path, "repo")
	if err := os.MkdirAll(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "file"), []byte("main content"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 測定対象から外れる実体を root 直下に置き、slot 分だけを数えていることを確かめる。
	if err := os.WriteFile(filepath.Join(cfg.Storage.WorktreeRoot, "outside"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	repos := []state.SlotRepository{{RepositoryID: "repository", DirName: "repo", WorktreePath: worktree, State: "READY", BaseOID: "oid", Fingerprint: "fingerprint"}}
	session := state.Session{ID: "session", WorkspaceID: workspaceID, SlotID: "slot", State: "ACTIVE", AgentKind: "codex", TokenHash: state.HashToken("session")}
	if _, err := store.CreateSlotSession(ctx, slot, repos, session, ""); err != nil {
		t.Fatal(err)
	}

	manager.measureSlotUsage(ctx, "slot", 1)
	sample, measured := manager.slotUsage["slot"]
	if !measured || sample.usage.Files != 1 || sample.measuredAt.IsZero() {
		t.Fatalf("slot sample=%+v measured=%v", sample, measured)
	}
	cacheName := filepath.ToSlash(filepath.Join(slot.RelPath, "repo", "file"))
	// 共有判定の cache は root 単位で持ち、次の root 全体の測定が再判定を省けるようにする。
	if workspace.SharingSupported() && len(manager.sharedFiles[filepath.Clean(cfg.Storage.WorktreeRoot)]) != 1 {
		t.Fatalf("shared cache=%+v", manager.sharedFiles)
	}
	// 共有元を削除した測定では、対象 slot の古い cache entry も破棄する。
	if err := os.Remove(filepath.Join(mainPath, "file")); err != nil {
		t.Fatal(err)
	}
	manager.measureSlotUsage(ctx, "slot", 1)
	if _, kept := manager.sharedFiles[filepath.Clean(cfg.Storage.WorktreeRoot)][cacheName]; kept {
		t.Fatalf("unverifiable cache entry survived: %+v", manager.sharedFiles)
	}
	if !workspace.SharingSupported() {
		return
	}
	// 準備直後に測れているので、周期測定を待たずに方式が決まる。
	if view := slotView(state.SlotSummary{SlotID: "slot", State: "LEASED"}, manager.slotUsage); view.CopyMode == "" {
		t.Fatalf("slot view=%+v", view)
	}
}

func TestMeasureRootUsageKeepsSlotsMeasuredAfterItsTargetSnapshot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store, err := openTestStoreAtPath(t, filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.Defaults()
	cfg.Storage.WorktreeRoot = filepath.Join(root, "worktrees")
	manager := testManager(t, cfg, store)
	defer manager.Close()

	// 対象一覧を撮った後に準備が終わった slot は今回の測定に入らないため、上書きすると pending へ戻る。
	manager.slotUsage["fresh"] = slotUsageSample{usage: workspace.SlotUsage{Files: 2}, measuredAt: time.Now().Add(time.Hour)}
	// 前回の測定で消えた slot は残さない。
	manager.slotUsage["gone"] = slotUsageSample{usage: workspace.SlotUsage{Files: 3}, measuredAt: time.Now().Add(-time.Hour)}
	manager.measureRootUsage(context.Background())

	if sample, kept := manager.slotUsage["fresh"]; !kept || sample.usage.Files != 2 {
		t.Fatalf("fresh sample=%+v kept=%v", sample, kept)
	}
	if _, kept := manager.slotUsage["gone"]; kept {
		t.Fatalf("stale sample survived: %+v", manager.slotUsage)
	}
}

func TestRootDirectoryUsageFailsWhenAnEntryIsUnreadable(t *testing.T) {
	t.Parallel()
	_, manager, _, _, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	// 走査は予約 namespace の配下へしか降りないので、読めない entry もその配下に置く。
	blocked := filepath.Join(root, unboundNamespace, "blocked")
	if _, _, err := manager.createSlotRoot(blocked, blocked); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o700) })

	if _, _, err := manager.rootDirectoryUsage(t.Context(), root, nil, nil, 1); err == nil {
		t.Fatal("root directory usage succeeded despite an unreadable entry")
	}
}

// 削除の完了した slot は、次の周期測定を待たずに Status の Disk から消えることを検査する。
// `wx clear` の直後に消えた分が残ると、利用者は空いたはずの容量を確認できない。
func TestRemovedSlotLeavesTheRootTotalWithoutWaitingForTheNextMeasurement(t *testing.T) {
	t.Parallel()
	ctx, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	slotID := domain.StableID("remove-slot", "usage")
	slot := testSlot(t, manager, string(workspaceRecord.ID), slotID, 1, "REMOVING")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slot.Path, "payload"), make([]byte, 65536), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.measureRootUsage(ctx)
	measured := statusRootUsage(t, manager, root)
	if measured.AllocatedBytes < 65536 {
		t.Fatalf("root usage did not account for the slot payload: %+v", measured)
	}

	if err := manager.removeSlotJob(ctx, state.Job{SlotID: slotID}); err != nil {
		t.Fatal(err)
	}
	if _, kept := manager.slotUsage[slotID]; kept {
		t.Fatalf("removed slot sample survived: %+v", manager.slotUsage)
	}
	after := statusRootUsage(t, manager, root)
	if after.AllocatedBytes > measured.AllocatedBytes-65536 {
		t.Fatalf("root usage kept the removed slot: before=%+v after=%+v", measured, after)
	}
	// 引いただけで測り直してはいないので、root の他の部分の鮮度を表す測定時刻は動かない。
	if after.MeasuredAt != measured.MeasuredAt {
		t.Fatalf("measured_at changed without a new measurement: before=%q after=%q", measured.MeasuredAt, after.MeasuredAt)
	}
}

// 測定後に増えた slot を引いても root 合計を負にしない。負の使用量は Status で意味を持たない。
func TestForgetSlotUsageStopsTheSubtractionAtZero(t *testing.T) {
	t.Parallel()
	_, manager, _, _, _, _ := managerCoverageFixture(t)
	root := filepath.Clean(manager.Config().Storage.WorktreeRoot)
	manager.rootUsage = map[string]rootUsageSample{root: {bytes: 100, allocated: 200, shared: 50, measuredAt: time.Now()}}
	manager.slotUsage["slot"] = slotUsageSample{usage: workspace.SlotUsage{LogicalBytes: 400, AllocatedBytes: 800, SharedBytes: 200}}
	manager.usageShares = map[string]usageShare{"slot": {root: root, logical: 400, allocated: 800, shared: 200}}

	manager.forgetSlotUsage("slot")
	if sample := manager.rootUsage[root]; sample.bytes != 0 || sample.allocated != 0 || sample.shared != 0 {
		t.Fatalf("root sample went negative: %+v", sample)
	}
	if _, kept := manager.usageShares["slot"]; kept {
		t.Fatalf("the forgotten share survived: %+v", manager.usageShares)
	}
}

// 合計と削除量が一致する境界でも、残量は負にならず正確に 0 になる。
func TestSubtractUsageReturnsZeroAtTheEqualBoundary(t *testing.T) {
	t.Parallel()
	if got := subtractUsage(200, 200); got != 0 {
		t.Fatalf("remaining usage=%d want 0", got)
	}
}

// 使用量の測り直しは1本に保ち、走っている間に届いた要求は畳んで追加の1巡にする。
// 一巡ごとに root 全体を歩き直すため、削除や準備が連続した回に walk を要求数だけ重ねない。
func TestRootUsageMeasurementRequestsCoalesceIntoOneSweep(t *testing.T) {
	t.Parallel()
	_, manager, _, _, _, _ := managerCoverageFixture(t)
	if !manager.claimRootUsageMeasurement() {
		t.Fatal("the first request did not take the sweep")
	}
	if manager.claimRootUsageMeasurement() || manager.claimRootUsageMeasurement() {
		t.Fatal("a concurrent request started a second sweep")
	}
	if !manager.nextRootUsageMeasurement() {
		t.Fatal("the folded requests were dropped")
	}
	if manager.nextRootUsageMeasurement() {
		t.Fatal("the sweep repeated without a pending request")
	}
	if !manager.claimRootUsageMeasurement() {
		t.Fatal("the released sweep could not be retaken")
	}
}

// 準備の終わった slot は、周期測定を待たずに root 合計へ現れる。
// 容量が変わってから Disk が追いつくまでの目標は 10 秒で、待ち時間の上限でそれを検査する。
func TestPreparedSlotEntersTheRootTotalWithoutWaitingForTheNextMeasurement(t *testing.T) {
	t.Parallel()
	ctx, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	manager.measureRootUsage(ctx)
	before := statusRootUsage(t, manager, root)

	slotID := domain.StableID("prepared-slot", "usage")
	slot := testSlot(t, manager, string(workspaceRecord.ID), slotID, 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	const payload = 65536
	if err := os.WriteFile(filepath.Join(slot.Path, "payload"), make([]byte, payload), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.scheduleSlotUsageMeasurement(slotID)

	deadline := time.Now().Add(10 * time.Second)
	for {
		after := statusRootUsage(t, manager, root)
		if after.AllocatedBytes >= before.AllocatedBytes+payload {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("root total did not pick up the prepared slot: before=%+v after=%+v", before, after)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 準備中の slot は書き込みの途中を歩くので、その途中経過をその slot の使用量として公開しない。
// 実体は root 合計に数えたままにし、登録外の容量へ移して警告に見せない。
func TestMeasureRootUsageSkipsSlotsThatAreStillBeingPrepared(t *testing.T) {
	t.Parallel()
	_, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	slotRoot := filepath.Join(root, string(workspaceRecord.ID), "slot")
	if _, _, err := manager.createSlotRoot(slotRoot, slotRoot); err != nil {
		t.Fatalf("create slot root: %v", err)
	}
	if _, err := store.CreateStandby(t.Context(), slotAtPath(t, manager, string(workspaceRecord.ID), "slot", slotRoot, 1, "PREPARING"), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotRoot, "payload"), make([]byte, 8192), 0o600); err != nil {
		t.Fatal(err)
	}

	manager.measureRootUsage(t.Context())
	manager.mu.RLock()
	_, published := manager.slotUsage["slot"]
	manager.mu.RUnlock()
	if published {
		t.Fatal("published the usage of a slot that is still being prepared")
	}
	measured := statusRootUsage(t, manager, root)
	if measured.AllocatedBytes < 8192 {
		t.Fatalf("root usage lost the bytes of the preparing slot: %+v", measured)
	}

	// 準備が終われば次の測定で載る。準備中に落としたまま忘れないことを検査する。
	if err := store.SetSlotState(t.Context(), "slot", []string{"PREPARING"}, "READY", ""); err != nil {
		t.Fatal(err)
	}
	manager.measureRootUsage(t.Context())
	manager.mu.RLock()
	sample, measuredSlot := manager.slotUsage["slot"]
	manager.mu.RUnlock()
	if !measuredSlot || sample.usage.AllocatedBytes < 8192 {
		t.Fatalf("slot usage after preparation=%+v measured=%v", sample, measuredSlot)
	}
}

// 準備中に walk が root 合計へ数えた slot は、準備完了後の slot 単位の測定で二重に数えない。
// 差分更新は walk が記録した寄与量との差だけを足すため、中身が変わらなければ合計も変わらない。
func TestPreparedSlotWalkedDuringPreparationIsNotCountedTwice(t *testing.T) {
	t.Parallel()
	ctx, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	slotRoot := filepath.Join(root, string(workspaceRecord.ID), "slot")
	if _, _, err := manager.createSlotRoot(slotRoot, slotRoot); err != nil {
		t.Fatalf("create slot root: %v", err)
	}
	if _, err := store.CreateStandby(ctx, slotAtPath(t, manager, string(workspaceRecord.ID), "slot", slotRoot, 1, "PREPARING"), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotRoot, "payload"), make([]byte, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.measureRootUsage(ctx)
	walked := statusRootUsage(t, manager, root)

	if err := store.SetSlotState(ctx, "slot", []string{"PREPARING"}, "READY", ""); err != nil {
		t.Fatal(err)
	}
	manager.measureSlotUsage(ctx, "slot", 1)
	after := statusRootUsage(t, manager, root)
	if after.AllocatedBytes != walked.AllocatedBytes || after.Bytes != walked.Bytes {
		t.Fatalf("the prepared slot was counted twice: walked=%+v after=%+v", walked, after)
	}
	manager.mu.RLock()
	sample, published := manager.slotUsage["slot"]
	manager.mu.RUnlock()
	if !published || sample.usage.AllocatedBytes < 8192 {
		t.Fatalf("slot usage after preparation=%+v published=%v", sample, published)
	}
	// 差分更新は walk の鮮度を表す measured_at を動かさない。
	if after.MeasuredAt != walked.MeasuredAt {
		t.Fatalf("measured_at moved without a walk: walked=%q after=%q", walked.MeasuredAt, after.MeasuredAt)
	}
}

// slot 単位の測定は増えた分だけを root 合計へ足し、同じ slot の 2 回目の測定で前回分を重ねない。
func TestSlotMeasurementMovesTheRootTotalByTheDifference(t *testing.T) {
	t.Parallel()
	ctx, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	slotID := domain.StableID("grown-slot", "usage")
	slot := testSlot(t, manager, string(workspaceRecord.ID), slotID, 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	manager.measureRootUsage(ctx)
	before := statusRootUsage(t, manager, root)

	const payload = 65536
	if err := os.WriteFile(filepath.Join(slot.Path, "payload"), make([]byte, payload), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.measureSlotUsage(ctx, slotID, 1)
	grown := statusRootUsage(t, manager, root)
	if grown.AllocatedBytes < before.AllocatedBytes+payload {
		t.Fatalf("root total did not pick up the grown slot: before=%+v grown=%+v", before, grown)
	}
	manager.measureSlotUsage(ctx, slotID, 1)
	if again := statusRootUsage(t, manager, root); again.AllocatedBytes != grown.AllocatedBytes {
		t.Fatalf("a second measurement of the same slot moved the total: grown=%+v again=%+v", grown, again)
	}
	// 差分で積み上げた合計は、全体 walk で数え直した値と一致する。
	manager.measureRootUsage(ctx)
	if walked := statusRootUsage(t, manager, root); walked.AllocatedBytes != grown.AllocatedBytes {
		t.Fatalf("difference updates drifted from the walk: grown=%+v walked=%+v", grown, walked)
	}
}

// 削除と並走した測定が forget の後に載っても、回収済みの slot を root 合計へ戻さない。
func TestSlotMeasurementAfterRemovalDoesNotRestoreTheSlot(t *testing.T) {
	t.Parallel()
	ctx, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	slotID := domain.StableID("raced-slot", "usage")
	slot := testSlot(t, manager, string(workspaceRecord.ID), slotID, 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slot.Path, "payload"), make([]byte, 65536), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.measureRootUsage(ctx)
	measured := statusRootUsage(t, manager, root)
	manager.forgetSlotUsage(slotID)
	forgotten := statusRootUsage(t, manager, root)
	// 登録が残っている間に測って載せた値は、その後の回収で引き直される。
	manager.measureSlotUsage(ctx, slotID, 1)
	if err := store.SetSlotState(ctx, slotID, []string{"READY"}, "ARCHIVED", ""); err != nil {
		t.Fatal(err)
	}
	manager.forgetSlotUsage(slotID)
	manager.forgetSlotUsage(slotID)
	if after := statusRootUsage(t, manager, root); after.AllocatedBytes != forgotten.AllocatedBytes || forgotten.AllocatedBytes >= measured.AllocatedBytes {
		t.Fatalf("removed slot stayed in the total: measured=%+v forgotten=%+v after=%+v", measured, forgotten, after)
	}
	// 回収後に載った測定は、登録を引き直して自分で取り消す。
	manager.measureSlotUsage(ctx, slotID, 1)
	manager.mu.RLock()
	_, kept := manager.slotUsage[slotID]
	manager.mu.RUnlock()
	if kept {
		t.Fatal("a measurement of an archived slot was published")
	}
}

// 返却で保存した workspace snapshot は、root 全体を歩かずにファイル 1 個分だけ root 合計へ入る。
func TestSavedWorkspaceSnapshotEntersTheRootTotalWithoutAWalk(t *testing.T) {
	t.Parallel()
	ctx, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := manager.Config().Storage.WorktreeRoot
	slot := testSlot(t, manager, string(workspaceRecord.ID), "slot", 1, "LEASED")
	session := state.Session{ID: "session", WorkspaceID: string(workspaceRecord.ID), SlotID: "slot", State: "ACTIVE", AgentKind: "codex", TokenHash: state.HashToken("session")}
	if _, err := store.CreateSlotSession(ctx, slot, nil, session, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slot.Path, "notes.txt"), make([]byte, 65536), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.measureRootUsage(ctx)
	before := statusRootUsage(t, manager, root)

	owner, _, err := domain.OpenOwnedRoot(root, root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.SnapshotWorkspaceAt(ctx, slot.Path, root, slot.RootID, owner, session.ID, nil, time.Now().Add(time.Hour))
	_ = owner.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveWorkspaceSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	manager.measureSnapshotUsage(ctx, session.ID)
	key := snapshotUsageKey(session.ID)
	manager.mu.RLock()
	sample, measured := manager.slotUsage[key]
	manager.mu.RUnlock()
	if !measured || sample.usage.Files != 1 || sample.usage.AllocatedBytes == 0 {
		t.Fatalf("snapshot sample=%+v measured=%v", sample, measured)
	}
	saved := statusRootUsage(t, manager, root)
	if saved.AllocatedBytes != before.AllocatedBytes+sample.usage.AllocatedBytes {
		t.Fatalf("root total did not pick up the snapshot: before=%+v saved=%+v snapshot=%+v", before, saved, sample.usage)
	}
	manager.measureRootUsage(ctx)
	if walked := statusRootUsage(t, manager, root); walked.AllocatedBytes != saved.AllocatedBytes {
		t.Fatalf("snapshot measurement drifted from the walk: saved=%+v walked=%+v", saved, walked)
	}
	manager.forgetSlotUsage(key)
	if after := statusRootUsage(t, manager, root); after.AllocatedBytes != before.AllocatedBytes {
		t.Fatalf("forgetting the snapshot did not return the total: before=%+v after=%+v", before, after)
	}
}

// walk の前後で登録や準備状態が変わったかを判定できる。変わった回の合計は途中の状態を混ぜているので測り直す。
func TestUsageTargetsSignatureNoticesRegistrationAndPreparation(t *testing.T) {
	t.Parallel()
	base := map[string][]workspace.SlotUsageTarget{"/root": {{SlotID: "a", RelPath: "w/a"}, {SlotID: "b", RelPath: "w/b"}}}
	reordered := map[string][]workspace.SlotUsageTarget{"/root": {{SlotID: "b", RelPath: "w/b"}, {SlotID: "a", RelPath: "w/a"}}}
	added := map[string][]workspace.SlotUsageTarget{"/root": {{SlotID: "a", RelPath: "w/a"}, {SlotID: "b", RelPath: "w/b"}, {SlotID: "c", RelPath: "w/c"}}}
	signature := usageTargetsSignature(base, map[string]bool{"a": true})
	if usageTargetsSignature(reordered, map[string]bool{"a": true}) != signature {
		t.Fatal("the order of the targets changed the signature")
	}
	if usageTargetsSignature(base, map[string]bool{}) == signature {
		t.Fatal("finishing a preparation did not change the signature")
	}
	if usageTargetsSignature(added, map[string]bool{"a": true}) == signature {
		t.Fatal("a new registration did not change the signature")
	}
}

// 全体 walk の周期は usage_scan_interval に従い、reload で周期が変われば待ちを作り直す。
// 短い待機に依存するため並列にしない。
func TestRootUsageWalkFollowsTheUsageScanInterval(t *testing.T) {
	_, manager, _, _, _, _ := managerCoverageFixture(t)
	root := filepath.Clean(manager.Config().Storage.WorktreeRoot)
	manager.usageReloads = make(chan struct{}, 1)
	manager.mu.Lock()
	manager.cfg.System.Storage.UsageScanInterval = config.Duration{Duration: time.Hour}
	// reconcile の周期は walk の周期に関係しない。
	manager.cfg.System.Discovery.ReconcileInterval = config.Duration{Duration: time.Millisecond}
	manager.mu.Unlock()
	measuredAt := func() time.Time {
		manager.mu.RLock()
		defer manager.mu.RUnlock()
		return manager.rootUsage[root].measuredAt
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager.ctx = ctx
	done := make(chan struct{})
	go func() { defer close(done); manager.maintainRootUsage() }()
	defer func() { cancel(); <-done }()

	waitUntil(t, 5*time.Second, func() bool { return !measuredAt().IsZero() })
	first := measuredAt()
	time.Sleep(200 * time.Millisecond)
	if got := measuredAt(); !got.Equal(first) {
		t.Fatalf("the walk ran again before the interval: first=%v got=%v", first, got)
	}
	manager.mu.Lock()
	manager.cfg.System.Storage.UsageScanInterval = config.Duration{Duration: 20 * time.Millisecond}
	manager.mu.Unlock()
	manager.usageReloads <- struct{}{}
	waitUntil(t, 5*time.Second, func() bool { return measuredAt().After(first) })
}

// walk の対象一覧を撮った後に載った slot 単位の実測は、walk の値より新しいので残し、root 合計もその値へ揃える。
// walk が数えた分を引いて実測値を足すので、同じ slot を二重に数えず、寄与量も実測値に揃う。
func TestMeasureRootUsageAlignsTheTotalWithNewerSlotMeasurements(t *testing.T) {
	t.Parallel()
	ctx, manager, store, workspaceRecord, _, _ := managerCoverageFixture(t)
	root := filepath.Clean(manager.Config().Storage.WorktreeRoot)
	slotID := domain.StableID("newer-slot", "usage")
	slot := testSlot(t, manager, string(workspaceRecord.ID), slotID, 1, "READY")
	if _, err := store.CreateStandby(ctx, slot, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slot.Path, "payload"), make([]byte, 65536), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.measureRootUsage(ctx)
	manager.mu.RLock()
	walkTotal := manager.rootUsage[root]
	walked := manager.slotUsage[slotID].usage
	manager.mu.RUnlock()

	newer := workspace.SlotUsage{Files: 1, LogicalBytes: 7, AllocatedBytes: walked.AllocatedBytes + 4096}
	ghost := workspace.SlotUsage{Files: 1, LogicalBytes: 3, AllocatedBytes: 8192}
	future := time.Now().Add(time.Hour)
	manager.mu.Lock()
	manager.slotUsage[slotID] = slotUsageSample{usage: newer, measuredAt: future}
	// 対象一覧に無い（walk の後に登録された）slot は、寄与量に記録した root の合計へ足す。
	manager.slotUsage["ghost"] = slotUsageSample{usage: ghost, measuredAt: future}
	manager.usageShares["ghost"] = usageShare{root: root}
	manager.mu.Unlock()
	manager.measureRootUsage(ctx)

	manager.mu.RLock()
	defer manager.mu.RUnlock()
	got := manager.rootUsage[root]
	wantAllocated := walkTotal.allocated - walked.AllocatedBytes + newer.AllocatedBytes + ghost.AllocatedBytes
	wantLogical := walkTotal.bytes - walked.LogicalBytes + newer.LogicalBytes + ghost.LogicalBytes
	if got.allocated != wantAllocated || got.bytes != wantLogical {
		t.Fatalf("root total=%+v want allocated=%d logical=%d (walk=%+v walked slot=%+v)", got, wantAllocated, wantLogical, walkTotal, walked)
	}
	if share := manager.usageShares[slotID]; share.allocated != newer.AllocatedBytes || share.root != root {
		t.Fatalf("slot share=%+v, want the newer measurement", share)
	}
	if share := manager.usageShares["ghost"]; share.allocated != ghost.AllocatedBytes {
		t.Fatalf("ghost share=%+v, want its measurement", share)
	}
	if manager.slotUsage[slotID].usage.AllocatedBytes != newer.AllocatedBytes {
		t.Fatalf("the newer slot measurement was overwritten: %+v", manager.slotUsage[slotID])
	}
}

// 測れなかった root は差分更新も差し引きも受け付けないので、周期を待たずに測り直す対象として扱う。
func TestRootUsageNeedsRetryAfterAFailedWalk(t *testing.T) {
	t.Parallel()
	_, manager, _, _, _, _ := managerCoverageFixture(t)
	root := filepath.Clean(manager.Config().Storage.WorktreeRoot)
	if !manager.rootUsageNeedsRetry() {
		t.Fatal("an unmeasured root did not ask for a retry")
	}
	manager.rootUsage = map[string]rootUsageSample{root: {measuredAt: time.Now()}}
	if manager.rootUsageNeedsRetry() {
		t.Fatal("a measured root asked for a retry")
	}
	manager.rootUsage = map[string]rootUsageSample{root: {err: "unreadable"}}
	if !manager.rootUsageNeedsRetry() {
		t.Fatal("a failed root did not ask for a retry")
	}
}
