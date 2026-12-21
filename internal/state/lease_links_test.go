package state

import (
	"context"
	"testing"
)

// symlink の後始末は、貸出か親のどちらかが使用中でなくなった時点で対象になり、
// 作成の確認はちょうどその反対の条件で成功する。
func TestLeaseLinksFollowTheLeaseAndItsOwner(t *testing.T) {
	t.Parallel()
	store := openTestStore(t)
	seedWorkspace(t, store)
	ctx := context.Background()
	seedLease(t, store, "owner", LeaseKindShell, "", "", 0)
	seedLease(t, store, "child", LeaseKindPath, "", "owner", 0)
	seedLease(t, store, "alone", LeaseKindPath, "", "", 0)
	seedLease(t, store, "unlinked", LeaseKindPath, "", "", 0)
	for _, id := range []string{"child", "alone"} {
		if _, err := store.db.ExecContext(ctx, `UPDATE sessions SET lease_link_path=?,lease_link_target=? WHERE id=?`, "/tmp/"+id, "/slots/"+id, id); err != nil {
			t.Fatal(err)
		}
	}
	setState := func(id, value string) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `UPDATE sessions SET state=? WHERE id=?`, value, id); err != nil {
			t.Fatal(err)
		}
	}
	check := func(step string, returned ...string) {
		t.Helper()
		links, err := store.ReturnedLeaseLinks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, link := range links {
			if link.Path != "/tmp/"+link.SessionID || link.Target != "/slots/"+link.SessionID {
				t.Fatalf("%s: link=%+v", step, link)
			}
			got[link.SessionID] = true
		}
		if len(got) != len(returned) {
			t.Fatalf("%s: returned links=%v, want %v", step, got, returned)
		}
		for _, id := range returned {
			if !got[id] {
				t.Fatalf("%s: returned links=%v, want %v", step, got, returned)
			}
		}
		for _, id := range []string{"child", "alone"} {
			if err := store.ConfirmLeaseLink(ctx, id, "token"); (err == nil) == got[id] {
				t.Fatalf("%s: confirm %s err=%v while returned=%v", step, id, err, got[id])
			}
		}
	}
	check("all active")
	setState("owner", "ENDED")
	check("owner ended", "child")
	setState("alone", "SNAPSHOTTING")
	check("lease returned", "child", "alone")

	if err := store.ConfirmLeaseLink(ctx, "unlinked", "token"); err == nil {
		t.Fatal("a lease without a link was confirmed")
	}
	if err := store.ConfirmLeaseLink(ctx, "child", "wrong"); err == nil {
		t.Fatal("a wrong token was accepted")
	}
	// 記録と違うパスを指定した消去は、書き直された記録を消さない。
	if err := store.ClearLeaseLink(ctx, LeaseLink{SessionID: "child", Path: "/tmp/other"}); err != nil {
		t.Fatal(err)
	}
	if links, err := store.ReturnedLeaseLinks(ctx); err != nil || len(links) != 2 {
		t.Fatalf("links=%+v err=%v", links, err)
	}
	if err := store.ClearLeaseLink(ctx, LeaseLink{SessionID: "child", Path: "/tmp/child"}); err != nil {
		t.Fatal(err)
	}
	if links, err := store.ReturnedLeaseLinks(ctx); err != nil || len(links) != 1 || links[0].SessionID != "alone" {
		t.Fatalf("links=%+v err=%v, want only alone", links, err)
	}
}
