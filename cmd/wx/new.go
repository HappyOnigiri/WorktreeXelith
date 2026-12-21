package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/pflag"

	"github.com/HappyOnigiri/WorktreeX/internal/i18n"
)

func runNew(ctx context.Context, args []string) int {
	ctx = commandContext(ctx)
	return runNewFrom(ctx, args, "")
}

func runNewFrom(ctx context.Context, args []string, cwd string) int {
	ctx = commandContext(ctx)
	fs := pflag.NewFlagSet("new", pflag.ContinueOnError)
	prs := fs.StringArray("pr", nil, "GitHub PR head (number, repo=number, or URL)")
	branches := fs.StringArray("branch", nil, "detached base branch")
	commits := fs.StringArray("commit", nil, "detached base commit")
	startPoint := fs.String("start-point", "", "revision resolved in the current directory")
	link := fs.String("link", "", "path that becomes a symlink to the workspace")
	jsonOut := fs.Bool("json", false, "print JSON")
	fs.Usage = func() { commandUsageLanguage(os.Stdout, "new", i18n.LanguageFromContext(ctx)) }
	if code, done := finishFlagParse(fs, "new", args); done {
		return code
	}
	if fs.NArg() != 0 {
		commandUsageLanguage(os.Stderr, "new", i18n.LanguageFromContext(ctx))
		return 2
	}
	if len(*prs) > 0 && len(*commits) > 0 {
		fmt.Fprintln(os.Stderr, i18n.T(ctx, "common.error", nil)+":", i18n.T(ctx, "cli.pr.conflict", nil))
		return 2
	}
	if fs.Changed("start-point") && len(*prs)+len(*branches)+len(*commits) > 0 {
		fmt.Fprintln(os.Stderr, i18n.T(ctx, "common.error", nil)+":", i18n.T(ctx, "cli.new.start_point_conflict", nil))
		return 2
	}
	client, code := leaseClient()
	if code != 0 {
		return code
	}
	client = client.WithPullRequests(*prs)
	if fs.Changed("start-point") {
		client = client.WithStartPoint(*startPoint)
	}
	if fs.Changed("link") {
		client = client.WithLeaseLink(*link)
	}
	if cwd != "" {
		return client.RunLeaseNewFrom(ctx, cwd, *branches, *commits, *jsonOut)
	}
	return client.RunLeaseNew(ctx, *branches, *commits, *jsonOut)
}
