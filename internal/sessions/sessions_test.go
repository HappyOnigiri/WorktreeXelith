package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/sessions/config"
	"github.com/HappyOnigiri/WorktreeX/internal/sessions/identity"
	"github.com/HappyOnigiri/WorktreeX/internal/sessions/scanner"
)

func TestScopeMatchesRootBoundariesAndArchivedIdentities(t *testing.T) {
	scope := &PickerScope{Scope: Scope{Roots: []ScopeRoot{{Prefix: "/work/project"}}, StableIDs: []string{"archived"}}}
	for _, tc := range []struct {
		cwd, id string
		want    bool
	}{
		{"/work/project", "", true}, {"/work/project/app", "", true}, {"/work/project-other", "", false}, {"/old/removed", "archived", true}, {"", "", false},
	} {
		if got := matchesScope(scanner.Session{CWD: tc.cwd, StableID: tc.id}, scope); got != tc.want {
			t.Fatalf("%+v: %v", tc, got)
		}
	}
	if !matchesScope(scanner.Session{}, nil) {
		t.Fatal("unrestricted scope rejected session")
	}
}

func writeHistory(t *testing.T, root, id, cwd string, at time.Time) {
	t.Helper()
	row, err := json.Marshal(map[string]any{"type": "user", "sessionId": id, "cwd": cwd, "message": map[string]any{"role": "user", "content": "タイトル"}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, id+".jsonl")
	if err := os.WriteFile(path, append(row, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// TestListKeepsOutOfScopeConversationsFlagged は、picker が 1 回の走査で scope を切り替えられるよう、
// scope 外の会話も一覧に残ってフラグだけで区別されることを確かめる。Continue は従来どおり scope 内に限る。
func TestListKeepsOutOfScopeConversationsFlagged(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	cfg := config.Config{Paths: config.PathsConfig{Claude: config.ToolPathsConfig{Sessions: []string{root}}}}
	inside := "44444444-4444-4444-8444-444444444444"
	outside := "55555555-5555-4555-8555-555555555555"
	writeHistory(t, root, inside, "/workspace/repo", time.Unix(10, 0))
	writeHistory(t, root, outside, "/elsewhere", time.Unix(20, 0))
	opts := PickOptions{Tool: "claude", Scope: &PickerScope{Scope: Scope{Roots: []ScopeRoot{{Prefix: "/workspace"}}}, Annotations: map[string]Annotation{}}}
	items, err := list(context.Background(), cfg, opts)
	if err != nil || len(items) != 2 {
		t.Fatalf("list items=%d err=%v, want 2", len(items), err)
	}
	// mtime の降順なので scope 外の新しい会話が先頭に来る。
	if items[0].session.SessionID != outside || items[0].inScope {
		t.Fatalf("first item=%+v, want %s outside the scope", items[0], outside)
	}
	if items[1].session.SessionID != inside || !items[1].inScope {
		t.Fatalf("second item=%+v, want %s inside the scope", items[1], inside)
	}
	if items[0].session.Size == 0 {
		t.Fatalf("size = %d, want the scanned file size", items[0].session.Size)
	}
	target, found, err := Continue(context.Background(), cfg, opts)
	if err != nil || !found || target.SessionID != inside {
		t.Fatalf("Continue = %+v found=%v err=%v, want %s", target, found, err, inside)
	}
	// scope を持たない呼び出しでは全件が scope 内として扱われる。
	all, err := list(context.Background(), cfg, PickOptions{Tool: "claude"})
	if err != nil || len(all) != 2 || !all[0].inScope || !all[1].inScope {
		t.Fatalf("unscoped list=%+v err=%v", all, err)
	}
}

// TestListSortsEqualMtimeByStableID は、同時刻の会話を StableID の順で
// 決定的に並べることを確かめる。
func TestListSortsEqualMtimeByStableID(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	cfg := config.Config{Paths: config.PathsConfig{Claude: config.ToolPathsConfig{Sessions: []string{root}}}}
	// filepath.WalkDir は native ID の辞書順で返すため、StableID が逆順になる
	// 組み合わせを使い、入力順に依存した並びを見逃さないようにする。
	first := "33333333-3333-4333-8333-333333333333"
	second := "44444444-4444-4444-8444-444444444444"
	at := time.Unix(100, 0)
	writeHistory(t, root, first, "/workspace", at)
	writeHistory(t, root, second, "/workspace", at)

	items, err := list(context.Background(), cfg, PickOptions{Tool: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("list items=%d, want 2", len(items))
	}
	want := []string{
		identity.ComputeSessionStableID("claude", second),
		identity.ComputeSessionStableID("claude", first),
	}
	for i, wantID := range want {
		if got := items[i].session.StableID; got != wantID {
			t.Fatalf("items[%d].StableID=%q, want %q (items=%+v)", i, got, wantID, items)
		}
	}
}

func TestListAcceptsCodexSessions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	codexRoot := filepath.Join(root, "codex")
	if err := os.MkdirAll(codexRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	id := "019e8bd5-4230-7403-b1aa-b48f42e564dc"
	path := filepath.Join(codexRoot, "rollout-2026-09-06T00-00-00-"+id+".jsonl")
	body := `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"/workspace"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":"Resume this"}}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Paths: config.PathsConfig{Codex: config.ToolPathsConfig{Sessions: []string{codexRoot}}}}
	items, err := list(context.Background(), cfg, PickOptions{Tool: "codex"})
	if err != nil || len(items) != 1 || items[0].session.Tool != "codex" {
		t.Fatalf("codex list=%+v err=%v, want one codex session", items, err)
	}
}

func TestContinueReadsEachInvocationAndIncludesInUse(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	cfg := config.Config{Paths: config.PathsConfig{Claude: config.ToolPathsConfig{Sessions: []string{root}}}}
	scope := &PickerScope{Scope: Scope{Roots: []ScopeRoot{{Prefix: "/workspace"}}}, Annotations: map[string]Annotation{}}
	oldID := "11111111-1111-4111-8111-111111111111"
	newID := "22222222-2222-4222-8222-222222222222"
	outsideID := "33333333-3333-4333-8333-333333333333"
	writeHistory(t, root, oldID, "/workspace/repo", time.Unix(10, 0))
	opts := ContinueOptions{Tool: "claude", Scope: scope}
	target, found, err := Continue(context.Background(), cfg, opts)
	if err != nil || !found || target.SessionID != oldID {
		t.Fatalf("initial: %+v %v %v", target, found, err)
	}
	writeHistory(t, root, newID, "/workspace/repo", time.Unix(20, 0))
	writeHistory(t, root, outsideID, "/workspace-other", time.Unix(30, 0))
	target, found, err = Continue(context.Background(), cfg, opts)
	if err != nil || !found || target.SessionID != newID {
		t.Fatalf("new history: %+v %v %v", target, found, err)
	}
	scope.Annotations[identity.ComputeSessionStableID("claude", newID)] = Annotation{InUse: true}
	target, found, err = Continue(context.Background(), cfg, opts)
	if err != nil || !found || target.SessionID != newID {
		t.Fatalf("latest in-use session: %+v %v %v", target, found, err)
	}
	target, found, err = Lookup(context.Background(), cfg, "claude", outsideID)
	if err != nil || !found || target.CWD != "/workspace-other" {
		t.Fatalf("cross-workspace lookup: %+v %v %v", target, found, err)
	}
	if _, found, err := Lookup(context.Background(), cfg, "claude", "missing"); err != nil || found {
		t.Fatalf("missing: %v %v", found, err)
	}
	scope.Annotations[identity.ComputeSessionStableID("claude", oldID)] = Annotation{InUse: true}
	if target, found, err := Continue(context.Background(), cfg, opts); err != nil || !found || target.SessionID != newID {
		t.Fatalf("all in-use: %+v %v %v", target, found, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Continue(ctx, cfg, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if _, _, err := Continue(context.Background(), cfg, ContinueOptions{Tool: "cursor"}); err == nil {
		t.Fatal("unsupported agent accepted")
	}
}

func TestOpenCacheFallsBackWhenCachePathCannotBeDetermined(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	cache, closeCache := openCache()
	if cache != nil {
		t.Fatal("openCache returned a database without a user cache directory")
	}
	closeCache()
}

// TestPickerOptionsCarriesScopeFlags は、走査結果から picker へ渡す表示条件を確かめる。
// scope があるときは scope 内の StableID だけがフィルタに入り、無いときはフィルタを作らない。
func TestPickerOptionsCarriesScopeFlags(t *testing.T) {
	items := []listItem{
		{session: scanner.Session{Tool: "claude", SessionID: "in", StableID: "in-id"}, inScope: true},
		{session: scanner.Session{Tool: "claude", SessionID: "out", StableID: "out-id"}},
	}
	annotations := map[string]Annotation{"in-id": {Text: "復元可"}}
	scoped := PickOptions{Tool: "claude", Scope: &PickerScope{Label: "workspace", Annotations: annotations}}
	sessionList, picker := pickerOptions(items, scoped)
	if len(sessionList) != 2 || sessionList[1].StableID != "out-id" {
		t.Fatalf("session list=%+v, want both conversations in scan order", sessionList)
	}
	if picker.Label != "claude · workspace" {
		t.Fatalf("label=%q", picker.Label)
	}
	if picker.Scope == nil || len(picker.Scope.InScope) != 1 || !picker.Scope.InScope["in-id"] {
		t.Fatalf("scope filter=%+v, want only the in-scope StableID", picker.Scope)
	}
	if picker.Annotations["in-id"].Text != "復元可" {
		t.Fatalf("annotations=%+v", picker.Annotations)
	}

	// --all では scope を保ったまま初期表示だけ広げるため、Ctrl-A と注記が残る。
	_, widened := pickerOptions(items, PickOptions{Tool: "claude", Scope: &PickerScope{Label: "workspace", Annotations: annotations}, StartWidened: true})
	if !widened.StartWidened || widened.Scope == nil || !widened.Scope.InScope["in-id"] {
		t.Fatalf("widened picker options=%+v, want the scope filter kept", widened)
	}

	_, unscoped := pickerOptions(items, PickOptions{Tool: "claude"})
	if unscoped.Scope != nil || unscoped.Annotations != nil || unscoped.Label != "claude" {
		t.Fatalf("unscoped picker options=%+v, want no scope information", unscoped)
	}
}
