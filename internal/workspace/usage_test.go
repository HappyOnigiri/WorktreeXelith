package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// usageRoots は wx root と main worktree を用意し、slot 1 個分の測定対象を返す。
func usageRoots(t *testing.T) (*os.Root, string, []SlotUsageTarget) {
	t.Helper()
	rootPath, mainPath := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootPath, "workspace", "slot", "repo", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mainPath, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	targets := []SlotUsageTarget{{SlotID: "slot", RelPath: "workspace/slot", Repositories: map[string]string{"repo": mainPath}}}
	return root, mainPath, targets
}

// testUsageNamespaces は daemon が渡す予約 namespace と同じ形の降下条件を返す。
// 綴りの正は internal/daemon 側にあり、ここでは走査の分岐だけを再現する。
func testUsageNamespaces() []UsageNamespace {
	return []UsageNamespace{{Path: "_unbound"}, {Path: "_recovery/workspace-snapshots", Files: true}}
}

func TestUsageEntryScopesRejectsUnsafeNamespacesAndKeepsValidBoundaries(t *testing.T) {
	t.Parallel()
	entries := usageEntryScopes(nil, []UsageNamespace{
		{Path: "."},
		{Path: "/"},
		{Path: "../escape"},
		{Path: "valid/ns"},
		{Path: "snapshots", Files: true},
	})
	for _, invalid := range []string{".", "/", "../escape"} {
		if _, ok := entries[invalid]; ok {
			t.Fatalf("unsafe namespace %q was registered: %v", invalid, entries)
		}
	}
	if got := entries["valid"]; got != usageScopeGate {
		t.Fatalf("valid namespace gate=%v, want %v", got, usageScopeGate)
	}
	if got := entries["valid/ns"]; got != usageScopeNamespace {
		t.Fatalf("valid namespace scope=%v, want %v", got, usageScopeNamespace)
	}
	if got := entries["snapshots"]; got != usageScopeSnapshots {
		t.Fatalf("snapshot namespace scope=%v, want %v", got, usageScopeSnapshots)
	}
}

func usageWrite(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMeasureRootUsageAttributesFilesToSlots(t *testing.T) {
	t.Parallel()
	root, mainPath, targets := usageRoots(t)
	slotRepo := filepath.Join(root.Name(), "workspace", "slot", "repo")
	usageWrite(t, slotRepo, "nested/file", "slot content")
	usageWrite(t, mainPath, "nested/file", "main content")
	// slot を並べる namespace 配下の登録外 directory は、管理容量に含めず登録外の容量として報告する。
	if err := os.MkdirAll(filepath.Join(root.Name(), "workspace", "other-slot"), 0o755); err != nil {
		t.Fatal(err)
	}
	usageWrite(t, filepath.Join(root.Name(), "workspace", "other-slot"), "leftover", "leftover content")
	// root 直下の無関係な実体は列挙も削除もできないので、どちらの数字にも入れない。
	usageWrite(t, root.Name(), "outside", "outside content")

	usage, cache, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	slot, measured := usage.Slots["slot"]
	if !measured || slot.Files != 1 || slot.LogicalBytes != int64(len("slot content")) {
		t.Fatalf("slot usage=%+v measured=%v", slot, measured)
	}
	if usage.LogicalBytes != int64(len("slot content")) {
		t.Fatalf("root logical bytes=%d", usage.LogicalBytes)
	}
	if repository := slot.Repositories["repo"]; repository.Files != 1 || repository.LogicalBytes != int64(len("slot content")) {
		t.Fatalf("repository usage=%+v, want the repository file", slot.Repositories)
	}
	if usage.AllocatedBytes != slot.AllocatedBytes || slot.AllocatedBytes == 0 || usage.UnmanagedBytes == 0 {
		t.Fatalf("allocated root=%d slot=%d", usage.AllocatedBytes, slot.AllocatedBytes)
	}
	if !SharingSupported() {
		if slot.Compared != 0 || len(cache) != 0 {
			t.Fatalf("compared without CoW support: %+v cache=%d", slot, len(cache))
		}
		return
	}
	// size が違うファイルは開くまでもなく共有対象外になる。
	if slot.Compared != 1 || slot.SharedFiles != 0 || slot.SharedBytes != 0 {
		t.Fatalf("differing files reported as shared: %+v", slot)
	}
	if len(cache) != 1 {
		t.Fatalf("cache=%+v", cache)
	}
}

func TestMeasureRootUsageDoesNotCompareEmptyRepositoryFiles(t *testing.T) {
	t.Parallel()
	root, mainPath, targets := usageRoots(t)
	if err := os.WriteFile(filepath.Join(root.Name(), "workspace", "slot", "repo", "empty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainPath, "empty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	usage, cache, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	slot := usage.Slots["slot"]
	if slot.Compared != 0 || slot.SharedFiles != 0 || len(cache) != 0 {
		t.Fatalf("empty file comparison=%+v cache=%+v, want no comparison", slot, cache)
	}
}

func TestMeasureSlotUsageWalksOnlyThatSlot(t *testing.T) {
	t.Parallel()
	root, mainPath, targets := usageRoots(t)
	slotRepo := filepath.Join(root.Name(), "workspace", "slot", "repo")
	usageWrite(t, slotRepo, "nested/file", "shared content")
	usageWrite(t, mainPath, "nested/file", "shared content")
	// slot の外を走査していれば、この実体が Files に混ざって検出できる。
	usageWrite(t, root.Name(), "outside", "outside content")

	slot, cache, err := MeasureSlotUsage(context.Background(), root, targets[0], nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if slot.Files != 1 || slot.LogicalBytes != int64(len("shared content")) {
		t.Fatalf("slot usage=%+v", slot)
	}
	if !SharingSupported() {
		if slot.Compared != 0 || len(cache) != 0 {
			t.Fatalf("compared without CoW support: %+v cache=%d", slot, len(cache))
		}
		return
	}
	// 共有判定は root 全体を測るときと同じ結果になり、cache も同じ root 相対 path で引ける。
	if slot.Compared != 1 || len(cache) != 1 {
		t.Fatalf("slot usage=%+v cache=%+v", slot, cache)
	}
	if _, ok := cache["workspace/slot/repo/nested/file"]; !ok {
		t.Fatalf("cache=%+v", cache)
	}
}

func TestMeasureSlotUsageFailsWhenTheSlotIsGone(t *testing.T) {
	t.Parallel()
	root, _, _ := usageRoots(t)
	target := SlotUsageTarget{SlotID: "slot", RelPath: "workspace/removed"}
	if _, _, err := MeasureSlotUsage(context.Background(), root, target, nil, 1); err == nil {
		t.Fatal("measuring a missing slot succeeded")
	}
}

func TestMeasureRootUsageStopsOnCanceledContext(t *testing.T) {
	t.Parallel()
	root, _, targets := usageRoots(t)
	usageWrite(t, filepath.Join(root.Name(), "workspace", "slot", "repo"), "file", "content")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := MeasureRootUsage(ctx, root, targets, testUsageNamespaces(), nil, 1); err == nil {
		t.Fatal("canceled measurement succeeded")
	}
}

func TestMeasureRootUsageIgnoresUnusableTargets(t *testing.T) {
	t.Parallel()
	root, mainPath, _ := usageRoots(t)
	targets := []SlotUsageTarget{
		{SlotID: "", RelPath: "workspace/slot"},
		{SlotID: "root", RelPath: "."},
		{SlotID: "escaping", RelPath: ".."},
		{SlotID: "slot", RelPath: "workspace/slot", Repositories: map[string]string{"": mainPath, "repo": ""}},
	}
	usage, _, err := MeasureRootUsage(context.Background(), root, targets, testUsageNamespaces(), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Slots) != 1 {
		t.Fatalf("slots=%+v", usage.Slots)
	}
	if _, ok := usage.Slots["slot"]; !ok {
		t.Fatalf("slots=%+v", usage.Slots)
	}
}

// prefix 表は root 相対 path をキーにするので、走査は降りた先の path を 1 度引くだけで境界を判別できる。
func TestUsagePrefixesKeysBoundariesByRootRelativePath(t *testing.T) {
	t.Parallel()
	samples := map[string]SlotUsage{}
	slots, files, repositories := usagePrefixes([]SlotUsageTarget{
		{SlotID: "slot", RelPath: "workspace/slot/", Repositories: map[string]string{"repo": "/main"}},
		{SlotID: "snapshot:session", RelPath: "_recovery/workspace-snapshots/a.tar", File: true},
	}, samples)
	if slots["workspace/slot"] != "slot" || len(slots) != 1 {
		t.Fatalf("slots=%+v", slots)
	}
	// ファイルの登録は directory 境界に現れないため、別の表へ入る。
	if files["_recovery/workspace-snapshots/a.tar"] != "snapshot:session" || len(files) != 1 {
		t.Fatalf("files=%+v", files)
	}
	repository, ok := repositories["workspace/slot/repo"]
	if !ok || repository.slotID != "slot" || repository.mainPath != "/main" {
		t.Fatalf("repositories=%+v", repositories)
	}
	if _, seeded := samples["slot"]; !seeded {
		t.Fatalf("samples=%+v", samples)
	}
}
