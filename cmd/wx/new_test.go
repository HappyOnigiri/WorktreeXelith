package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewCommandValidatesArgumentsAndHelp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	assertLeaseCommandHelp(t, "new", runNew)
	assertLeaseCommandExits(t, "new", runNew, []string{"extra"}, 2)
	assertLeaseCommandExits(t, "new", runNew, []string{"--discard"}, 2)
	for _, base := range []string{"--branch=main", "--commit=0123456", "--pr=1"} {
		assertLeaseCommandExits(t, "new", runNew, []string{"--start-point", "HEAD", base}, 2)
	}
	// daemon が居なければ失敗（1）で終える。
	assertLeaseCommandExits(t, "new", runNew, nil, 1)
}

// どちらのフラグも daemon へ接続する前に検証されるので、それぞれの検証エラーで値が渡ったことを確かめる。
func TestNewCommandPassesTheStartPointAndLink(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	occupied := filepath.Join(repo, "occupied")
	if err := os.WriteFile(occupied, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--start-point", "no-such-rev"}, "--start-point no-such-rev"},
		{[]string{"--link", occupied}, "occupied already exists"},
	} {
		exit := 0
		stderr := captureStderr(t, func() { exit = runNewFrom(context.Background(), test.args, repo) })
		if exit != 1 || !strings.Contains(stderr, test.want) {
			t.Errorf("wx new %v exit=%d stderr=%q, want %q", test.args, exit, stderr, test.want)
		}
	}
}
