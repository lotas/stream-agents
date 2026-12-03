package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRepoRoot(t *testing.T) {
	tmp := t.TempDir()
	mk := func(rel string) string {
		p := filepath.Join(tmp, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write := func(rel, data string) {
		if err := os.WriteFile(filepath.Join(tmp, rel), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	main := mk("repo")
	mk("repo/.git/worktrees/wt")
	mk("repo/sub")
	// An existing worktree outside the repo, absolute gitdir.
	wt := mk("elsewhere/wt")
	mk("elsewhere/wt/cmd/x")
	write("elsewhere/wt/.git", "gitdir: "+filepath.Join(main, ".git", "worktrees", "wt")+"\n")
	// Relative gitdir (worktree.useRelativePaths).
	rel := mk("repo/.claude/worktrees/rel")
	write("repo/.claude/worktrees/rel/.git", "gitdir: ../../../.git/worktrees/rel\n")
	// gitdir naming a path only a container had, under the devtainer layout.
	ctr := mk("repo/.devtainer/board/worktrees/T-1")
	write("repo/.devtainer/board/worktrees/T-1/.git", "gitdir: /nonexistent/workspace/.git/worktrees/T-1\n")
	// A submodule.
	sm := mk("repo/vendor/lib")
	write("repo/vendor/lib/.git", "gitdir: ../../.git/modules/lib\n")
	plain := mk("plain")
	mk("plain/.git")
	mk("plain/a/b")

	for _, tc := range []struct{ in, want string }{
		{wt, main},                         // existing, absolute gitdir
		{filepath.Join(wt, "cmd/x"), main}, // subdirectory of a worktree
		{rel, main},                        // relative gitdir
		{ctr, main},                        // container-only gitdir → path pattern
		{filepath.Join(main, ".devtainer/board/worktrees/T-9/sub"), main}, // deleted
		{filepath.Join(main, ".devtainer/board/worktrees"), main},         // the worktrees dir itself
		{"/gone/proj/.devtainer/board/worktrees/T-3", "/gone/proj"},       // deleted, repo gone too
		{"/gone/proj/.claude/worktrees/x", "/gone/proj"},
		{"/gone/proj/.worktrees/feat/a", "/gone/proj"},
		{"/gone/proj/.worktreesx/feat", "/gone/proj/.worktreesx/feat"}, // not a segment
		{main, main},
		{filepath.Join(main, "sub"), filepath.Join(main, "sub")},
		{plain, plain},
		{filepath.Join(plain, "a/b"), filepath.Join(plain, "a/b")},
		{sm, sm},
		{"/no/such/dir", "/no/such/dir"},
		{"", ""},
	} {
		if got := RepoRoot(tc.in); got != tc.want {
			t.Errorf("RepoRoot(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRepoRootsCache(t *testing.T) {
	var r repoRoots
	p := "/x/.claude/worktrees/a"
	if r.get(p) != "/x" || r.get(p) != "/x" || len(r.roots) != 1 {
		t.Fatalf("cache: %v", r.roots)
	}
}
