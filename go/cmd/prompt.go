package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zottiben/ai-worktree/go/internal/git"
	"github.com/zottiben/ai-worktree/go/internal/ui"
)

// Variables so tests can stand in for a person at a terminal.
var (
	isInteractive = ui.Interactive
	confirm       = ui.Confirm
)

// unsavedWork describes what resetting a worktree would discard: uncommitted
// changes and commits that no branch, tag or remote-tracking ref contains.
// Commits on a branch survive a reset, so they are not listed.
func unsavedWork(wtPath string) ([]string, error) {
	var lost []string
	dirty, err := git.IsDirty(wtPath)
	if err != nil {
		return nil, err
	}
	if dirty {
		lost = append(lost, "uncommitted changes")
	}
	commits, err := git.UnbranchedCommits(wtPath)
	if err != nil {
		return nil, err
	}
	if commits > 0 {
		lost = append(lost, fmt.Sprintf("%d %s on no branch", commits, plural("commit", commits)))
	}
	return lost, nil
}

// shellInside reports whether the current directory is dir or inside it.
func shellInside(dir string) bool {
	cwd, err := os.Getwd()
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(resolveDir(dir), resolveDir(cwd))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// printLeaveHint tells a user whose shell is still inside wtPath how to leave.
// where completes "Your shell is still ...". An awt subshell is left with
// 'exit'; any other shell is pointed at repoRoot.
func printLeaveHint(w io.Writer, wtPath, repoRoot, where string) {
	if dir := os.Getenv("AWT_DIR"); dir != "" && resolveDir(dir) == resolveDir(wtPath) {
		fmt.Fprintf(w, "🌳 This awt shell is still %s. Type 'exit' to leave.\n", where)
		return
	}
	fmt.Fprintf(w, "🌳 Your shell is still %s. Leave with: cd %s\n", where, ui.PrettyPath(repoRoot))
}

// resolveDir resolves symlinks where it can; a removed directory keeps its
// cleaned path.
func resolveDir(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return filepath.Clean(dir)
}
