package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func TestUsageFileCanCompareRequiresNonEmptyRegularRepositoryFile(t *testing.T) {
	t.Parallel()
	task := usageDirectory{repo: true}
	if !usageFileCanCompare(task, true, 1, true) {
		t.Fatal("non-empty regular repository file was not comparable")
	}
	for _, test := range []struct {
		name      string
		task      usageDirectory
		regular   bool
		size      int64
		available bool
	}{
		{name: "empty", task: task, regular: true, size: 0, available: true},
		{name: "not regular", task: task, regular: false, size: 1, available: true},
		{name: "not repository", task: usageDirectory{}, regular: true, size: 1, available: true},
		{name: "unsupported", task: task, regular: true, size: 1, available: false},
	} {
		if usageFileCanCompare(test.task, test.regular, test.size, test.available) {
			t.Errorf("%s file was unexpectedly comparable", test.name)
		}
	}
}

func TestUsageJoinKeepsRootRelativePaths(t *testing.T) {
	t.Parallel()
	if got := usageJoin(".", "leaf"); got != "leaf" {
		t.Fatalf("root child=%q", got)
	}
	if got := usageJoin("workspace/slot", "repo"); got != "workspace/slot/repo" {
		t.Fatalf("nested child=%q", got)
	}
}

func TestUsageRootTreatsShortIDDirectoryAsAReservedNamespace(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	reserved := filepath.Join(root.Name(), "abc123", "slot")
	if err := os.MkdirAll(reserved, 0o755); err != nil {
		t.Fatal(err)
	}
	usageWrite(t, reserved, "file", "reserved content")
	usage, _, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if usage.UnmanagedBytes == 0 {
		t.Fatalf("usage=%+v, want short-ID namespace contents to be traversed", usage)
	}
}

func TestUsageChildOfRejectsARepositoryRegisteredForAnotherSlot(t *testing.T) {
	t.Parallel()
	root, mainPath, _ := usageRoots(t)
	if err := os.MkdirAll(filepath.Join(root.Name(), "workspace", "foreign", "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	scan := newUsageScan(context.Background(), nil, nil, nil, 1)
	scan.repos["workspace/foreign/repo"] = usageRepository{slotID: "other", dirName: "repo", mainPath: mainPath}
	dir, err := openUsageDirectory(root, "workspace/foreign")
	if err != nil {
		t.Fatal(err)
	}
	task := usageDirectory{name: "workspace/foreign", slotID: "slot", scope: usageScopeTree, repo: true, dir: dir}
	child, descend, err := scan.childOf(task, "workspace/foreign/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	if !descend || child.repo {
		child.close()
		t.Fatalf("child=%+v descend=%t, want non-repository child", child, descend)
	}
	child.close()
}

func TestUsageChildOfKeepsAnOpenSourceSubtree(t *testing.T) {
	t.Parallel()
	root, mainPath, _ := usageRoots(t)
	scan, task := usageShareTask(t, root, mainPath, nil)
	child, descend, err := scan.childOf(task, "workspace/slot/repo/nested", "nested")
	if err != nil {
		t.Fatal(err)
	}
	if !descend || child.main == nil {
		child.close()
		t.Fatalf("child=%+v descend=%t, want source descriptor", child, descend)
	}
	child.close()
}

func TestUsageDirectoryCloseClosesTheSourceDescriptor(t *testing.T) {
	t.Parallel()
	root, mainPath, _ := usageRoots(t)
	dir, err := openUsageDirectory(root, "workspace/slot/repo")
	if err != nil {
		t.Fatal(err)
	}
	main := openUsageRepository(mainPath)
	task := usageDirectory{dir: dir, main: main}
	task.close()
	if _, err := dir.Readdirnames(1); err == nil {
		t.Fatal("slot descriptor remained open")
	}
	if _, err := main.Readdirnames(1); err == nil {
		t.Fatal("source descriptor remained open")
	}
}

// symlink は指し先へ降りずに 1 件として数える。辿ると slot の外の実体を管理容量に混ぜてしまう。
func TestMeasureRootUsageCountsSymlinksWithoutFollowingThem(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	slot := filepath.Join(root.Name(), "workspace", "slot")
	outside := t.TempDir()
	usageWrite(t, outside, "hidden", "hidden content")
	if err := os.Symlink(outside, filepath.Join(slot, "link")); err != nil {
		t.Fatal(err)
	}

	usage, _, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	// symlink 自身は通常ファイルではないため、件数には入るが論理サイズには足さない。
	if sample := usage.Slots["slot"]; sample.Files != 1 || sample.LogicalBytes != 0 {
		t.Fatalf("symlink was followed or skipped: %+v", sample)
	}
}

// 登録と違う slot の下に現れた repository path は共有元を持たず、共有判定の対象にもしない。
func TestMeasureRootUsageIgnoresRepositoriesOfAnotherSlot(t *testing.T) {
	t.Parallel()
	root, mainPath, _ := usageRoots(t)
	usageWrite(t, filepath.Join(root.Name(), "workspace", "slot", "repo"), "file", "content")
	usageWrite(t, mainPath, "file", "content")
	// repository は "other" の下にあると登録されているので、"slot" の下の同名 directory とは結びつかない。
	targets := []SlotUsageTarget{
		{SlotID: "slot", RelPath: "workspace/slot"},
		{SlotID: "other", RelPath: "workspace/other", Repositories: map[string]string{"repo": mainPath}},
	}

	usage, cache, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if sample := usage.Slots["slot"]; sample.Files != 1 || sample.Compared != 0 || sample.SharedBytes != 0 {
		t.Fatalf("foreign repository was compared: %+v", sample)
	}
	if len(cache) != 0 {
		t.Fatalf("cache=%+v", cache)
	}
}

// 走査は directory ごとに並列に走るため、合計と cache が worker 間で落ちないことを検査する。
func TestMeasureRootUsageAggregatesParallelDirectories(t *testing.T) {
	t.Parallel()
	root, mainPath, targets := usageRoots(t)
	slotRepo := filepath.Join(root.Name(), "workspace", "slot", "repo")
	const directories, perDirectory = 12, 8
	for i := range directories {
		name := fmt.Sprintf("dir%02d", i)
		for _, base := range []string{slotRepo, mainPath} {
			if err := os.MkdirAll(filepath.Join(base, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for j := range perDirectory {
			leaf := filepath.Join(name, fmt.Sprintf("file%02d", j))
			usageWrite(t, mainPath, leaf, "shared content")
			usageWrite(t, slotRepo, leaf, "shared content")
		}
	}

	usage, cache, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	sample := usage.Slots["slot"]
	if sample.Files != directories*perDirectory || usage.AllocatedBytes != sample.AllocatedBytes {
		t.Fatalf("parallel walk lost entries: %+v root=%d", sample, usage.AllocatedBytes)
	}
	if !SharingSupported() {
		return
	}
	if sample.Compared != directories*perDirectory || len(cache) != directories*perDirectory {
		t.Fatalf("parallel walk lost verdicts: %+v cache=%d", sample, len(cache))
	}
}

// 走査中に消えた entry は飛ばすだけにする。読めない entry は測定を失敗にして、部分集計を実測に見せない。
func TestMeasureRootUsageFailsOnUnreadableDirectories(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	blocked := filepath.Join(root.Name(), "workspace", "slot", "blocked")
	if err := os.MkdirAll(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o700) })

	if _, _, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1); err == nil {
		t.Fatal("measurement succeeded despite an unreadable directory")
	}
}

// 共有元に無い directory の下は共有判定の対象に数えたまま、判定できないので cache へ残さない。
func TestMeasureRootUsageComparesDirectoriesMissingFromTheSource(t *testing.T) {
	t.Parallel()
	root, mainPath, targets := usageRoots(t)
	generated := filepath.Join(root.Name(), "workspace", "slot", "repo", "generated")
	if err := os.MkdirAll(generated, 0o755); err != nil {
		t.Fatal(err)
	}
	usageWrite(t, generated, "artifact", "generated content")
	if _, err := os.Lstat(filepath.Join(mainPath, "generated")); !os.IsNotExist(err) {
		t.Fatalf("the source unexpectedly has the directory: %v", err)
	}

	usage, cache, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	sample := usage.Slots["slot"]
	if sample.Files != 1 || sample.SharedFiles != 0 || sample.SharedBytes != 0 {
		t.Fatalf("sample=%+v", sample)
	}
	if !SharingSupported() {
		return
	}
	if sample.Compared != 1 || len(cache) != 0 {
		t.Fatalf("sample=%+v cache=%+v", sample, cache)
	}
}

// ファイル 1 個で登録された対象は、directory 境界に現れなくてもその slot の使用量として数える。
// snapshot の archive はこの形の登録なので、境界だけで判定すると必ず登録外へ落ちる。
func TestMeasureRootUsageCountsFileTargetsAsRegistered(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	snapshots := filepath.Join(root.Name(), "_recovery", "workspace-snapshots")
	if err := os.MkdirAll(snapshots, 0o700); err != nil {
		t.Fatal(err)
	}
	usageWrite(t, snapshots, "registered.tar", "archive content")
	usageWrite(t, snapshots, "registered.tar.tmp-abc", "half written")
	targets = append(targets, SlotUsageTarget{
		SlotID: "snapshot:session", RelPath: "_recovery/workspace-snapshots/registered.tar", File: true,
	})

	usage, _, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	sample, measured := usage.Slots["snapshot:session"]
	if !measured || sample.Files != 1 || sample.LogicalBytes != int64(len("archive content")) {
		t.Fatalf("registered archive sample=%+v measured=%v", sample, measured)
	}
	// 共有元を持たない archive なので CoW の比較には回さない。
	if sample.Compared != 0 || sample.SharedBytes != 0 {
		t.Fatalf("archive was compared against a source: %+v", sample)
	}
	if usage.UnmanagedBytes == 0 {
		t.Fatal("the leftover temporary archive was not reported as unmanaged")
	}
	if usage.AllocatedBytes < sample.AllocatedBytes {
		t.Fatalf("root allocated=%d does not include the archive=%d", usage.AllocatedBytes, sample.AllocatedBytes)
	}
}

// 走査は予約 namespace の配下にしか降りない。列挙も削除もできない実体を数えると、未管理量を解消できなくなる。
func TestMeasureRootUsageIgnoresEntitiesOutsideTheReservedNamespaces(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	usageWrite(t, root.Name(), "notes.txt", "personal notes")
	unrelated := filepath.Join(root.Name(), "my-scratch")
	if err := os.MkdirAll(unrelated, 0o755); err != nil {
		t.Fatal(err)
	}
	usageWrite(t, unrelated, "file", "scratch content")
	// _recovery の下でも、snapshot の置き場以外へは降りない。
	other := filepath.Join(root.Name(), "_recovery", "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	usageWrite(t, other, "file", "recovery scratch")

	usage, _, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if usage.UnmanagedBytes != 0 || usage.AllocatedBytes != 0 {
		t.Fatalf("unrelated entities were measured: %+v", usage)
	}
}

// 登録外の実体は、slot を並べる層の directory 配下と snapshot の置き場のファイルに限って未管理として数える。
// この 2 つは `wx clear --unmanaged` が列挙して削除できる集合そのものである。
func TestMeasureRootUsageReportsOnlyDeletableEntitiesAsUnmanaged(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	leftover := filepath.Join(root.Name(), "workspace", "leftover-slot")
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatal(err)
	}
	usageWrite(t, leftover, "file", "leftover content")
	// namespace 直下に置かれたファイルは列挙されないので数えない。
	usageWrite(t, filepath.Join(root.Name(), "workspace"), "stray", "stray content")

	usage, _, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	// 未管理量は登録外 directory の中身だけで、namespace 直下の stray は入らない。
	if want := usageAllocatedOf(t, filepath.Join(leftover, "file")); usage.UnmanagedBytes != want {
		t.Fatalf("unmanaged=%d want=%d (the stray file must not be counted)", usage.UnmanagedBytes, want)
	}
	if sample := usage.Slots["slot"]; sample.Files != 0 {
		t.Fatalf("the unregistered directory was attributed to a slot: %+v", sample)
	}
}

// usageAllocatedOf はファイル 1 個の割当量を、測定と同じ st_blocks から求める。
func usageAllocatedOf(t *testing.T, path string) int64 {
	t.Helper()
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		t.Fatal(err)
	}
	return stat.Blocks * 512
}

// ファイルの登録は directory として開けないため、slot 1 個だけの部分測定には渡せない。
func TestMeasureSlotUsageRejectsFileTargets(t *testing.T) {
	t.Parallel()
	root, _, _ := usageRoots(t)
	target := SlotUsageTarget{SlotID: "snapshot:session", RelPath: "_recovery/workspace-snapshots/a.tar", File: true}
	if _, _, err := MeasureSlotUsage(context.Background(), root, target, nil, 1); err == nil {
		t.Fatal("a file target was accepted as a measurable slot")
	}
}

// 並列度 N は「呼び出し元の goroutine + 枠 N-1 本」になる。枠を N 本にすると設定値 1 で 2 並列になり、黙って CPU を倍使う。
func TestUsageGateCapacityLeavesTheCallerOutOfTheSlots(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ concurrency, want int }{
		{concurrency: -1, want: 0},
		{concurrency: 0, want: 0},
		{concurrency: 1, want: 0},
		{concurrency: 2, want: min(2, runtime.NumCPU()) - 1},
		{concurrency: usageMaxWorkers + 5, want: min(usageMaxWorkers, runtime.NumCPU()) - 1},
	} {
		if got := usageGateCapacity(test.concurrency); got != test.want {
			t.Errorf("usageGateCapacity(%d)=%d want %d", test.concurrency, got, test.want)
		}
	}
}

// 並列度 1 の走査は spawn の枠を持たず、子 directory を常に同じ goroutine で降りる。
func TestUsageScanWithConcurrencyOneNeverStartsAWorker(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	for _, dir := range []string{"a", "b", "c"} {
		if err := os.MkdirAll(filepath.Join(root.Name(), "workspace", "slot", "repo", dir, "deeper"), 0o755); err != nil {
			t.Fatal(err)
		}
		usageWrite(t, filepath.Join(root.Name(), "workspace", "slot", "repo", dir, "deeper"), "file", "content")
	}
	scan := newUsageScan(context.Background(), targets, testUsageNamespaces(), nil, 1)
	select {
	case scan.gate <- struct{}{}:
		t.Fatal("a concurrency of 1 left a slot for a second worker")
	default:
	}
	base, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	scan.measure(usageDirectory{name: ".", dir: base, scope: usageScopeRoot})
	// worker を待ち合わせる finish の前でも、並列度 1 なら measure が戻った時点で全 directory を数え終えている。
	scan.mu.Lock()
	walked := scan.usage.Slots["slot"].Files
	scan.mu.Unlock()
	if walked != 3 {
		t.Fatalf("files counted before finish=%d, want every directory walked by the caller", walked)
	}
	usage, _, err := scan.finish()
	if err != nil {
		t.Fatal(err)
	}
	if usage.Slots["slot"].Files != 3 {
		t.Fatalf("slot usage=%+v, want the three nested files", usage.Slots["slot"])
	}
}

// snapshot ファイル 1 個の単体測定は、root 全体の走査がその登録へ数える値と一致する。
// 返却時の差分更新は前回の walk の寄与量との差を root 合計へ足すため、数え方がずれると合計が漂う。
func TestMeasureUsageFileMatchesTheRootWalk(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	snapshots := filepath.Join(root.Name(), "_recovery", "workspace-snapshots")
	if err := os.MkdirAll(snapshots, 0o755); err != nil {
		t.Fatal(err)
	}
	usageWrite(t, snapshots, "registered.tar", "archive content")
	relPath := "_recovery/workspace-snapshots/registered.tar"
	targets = append(targets, SlotUsageTarget{SlotID: "snapshot:session", RelPath: relPath, File: true})
	walked, _, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	measured, err := MeasureUsageFile(root, relPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(measured, walked.Slots["snapshot:session"]) {
		t.Fatalf("file usage=%+v walk=%+v", measured, walked.Slots["snapshot:session"])
	}
	for _, invalid := range []string{".", "../escape", "_recovery/workspace-snapshots", "_recovery/workspace-snapshots/missing.tar"} {
		if _, err := MeasureUsageFile(root, invalid); err == nil {
			t.Errorf("MeasureUsageFile(%q) succeeded", invalid)
		}
	}
}
