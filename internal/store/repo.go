package store

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// worktreeDirs are the directories that known tools create git worktrees
// in, relative to the main repo: the devtainer board, Claude Code and the
// superpowers skill. They let RepoRoot fold worktrees that no longer exist.
var worktreeDirs = []string{
	"/.devtainer/board/worktrees",
	"/.claude/worktrees",
	"/.worktrees",
}

// RepoRoot returns the main repo of path when path is inside a git linked
// worktree, and path unchanged otherwise (plain repos and their
// subdirectories, submodules, non-git paths, ""). An existing worktree is
// recognised by its .git file (gitdir: <main>/.git/worktrees/<name>); a
// deleted one, or one whose gitdir names a path that doesn't exist here
// (written inside a container), by the worktreeDirs layouts.
func RepoRoot(path string) string {
	if path == "" {
		return ""
	}
	path = filepath.Clean(path)
	if root := gitdirRoot(path); root != "" {
		return root
	}
	if root := patternRoot(path); root != "" {
		return root
	}
	return path
}

// gitdirRoot walks up from path to the nearest .git entry and, when it is
// a linked worktree's .git file, returns the main repo it points to.
func gitdirRoot(path string) string {
	for dir := path; ; {
		gitPath := filepath.Join(dir, ".git")
		if fi, err := os.Stat(gitPath); err == nil {
			if fi.IsDir() {
				return ""
			}
			data, err := os.ReadFile(gitPath)
			if err != nil {
				return ""
			}
			gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
			if !ok {
				return ""
			}
			gitdir = strings.TrimSpace(gitdir)
			if !filepath.IsAbs(gitdir) {
				gitdir = filepath.Join(dir, gitdir)
			}
			gitdir = filepath.ToSlash(filepath.Clean(gitdir))
			i := strings.LastIndex(gitdir, "/.git/worktrees/")
			if i <= 0 {
				return "" // a submodule (.git/modules/…) or something else
			}
			main := filepath.FromSlash(gitdir[:i])
			if fi, err := os.Stat(filepath.Join(main, ".git")); err != nil || !fi.IsDir() {
				return ""
			}
			return main
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// patternRoot returns the part of path before the last worktreeDirs
// segment sequence, or "" when there is none.
func patternRoot(path string) string {
	p := filepath.ToSlash(path)
	best := -1
	for _, d := range worktreeDirs {
		for from := 0; ; {
			i := strings.Index(p[from:], d)
			if i < 0 {
				break
			}
			i += from
			if end := i + len(d); (end == len(p) || p[end] == '/') && i > best {
				best = i
			}
			from = i + 1
		}
	}
	if best <= 0 {
		return ""
	}
	return filepath.FromSlash(p[:best])
}

// repoRoots caches RepoRoot per path; the filesystem is read once per
// distinct working directory per process.
type repoRoots struct {
	mu    sync.Mutex
	roots map[string]string
}

func (r *repoRoots) get(path string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if root, ok := r.roots[path]; ok {
		return root
	}
	if r.roots == nil {
		r.roots = map[string]string{}
	}
	root := RepoRoot(path)
	r.roots[path] = root
	return root
}
