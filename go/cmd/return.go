package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zottiben/ai-worktree/go/internal/git"
	"github.com/zottiben/ai-worktree/go/internal/pool"
)

var returnYes bool

var returnCmd = &cobra.Command{
	Use:   "return [name|path]",
	Short: "Clean a worktree and give it back to the pool",
	Long: `Give a worktree back to the pool so it can be handed out for other work.
Return releases any lease or reservation, stops processes running in it and
resets it to a clean checkout of the default branch. The branch you worked on
is kept.

  awt return                   Return the worktree you are in ($AWT_DIR inside
                               an awt subshell).
  awt return <name>            Return a worktree in the current repo's pool.
  awt return <worktree-path>   Return exactly one worktree by path.

Names are those shown by 'awt status', e.g. 'awt return 3'. Existing relative
paths are treated as paths, not names; use ./path to explicitly name a path.

If the reset would discard uncommitted changes or commits on no branch, return
asks first. Pass --yes to skip the question. Without a terminal to ask on,
return fails instead of asking.`,
	Args: cobra.MaximumNArgs(1),
	RunE: returnRunE,
}

func init() {
	returnCmd.Flags().BoolVarP(&returnYes, "yes", "y", false, "Do not ask; discard uncommitted changes and commits on no branch")
	returnCmd.Flags().BoolVarP(&returnYes, "force", "f", false, "Same as --yes")
	rootCmd.AddCommand(returnCmd)
}

func returnRunE(cmd *cobra.Command, args []string) error {
	poolDir, wtPath, err := resolveCurrentOrTarget(args)
	if err != nil {
		return err
	}
	name := worktreeName(poolDir, wtPath)
	branch, _ := git.CurrentBranch(wtPath)

	if !returnYes {
		lost, err := unsavedWork(wtPath)
		if err != nil {
			return fmt.Errorf("cannot check worktree %s for unsaved work: %w. Re-run with --yes to return it anyway", name, err)
		}
		if len(lost) > 0 {
			what := strings.Join(lost, " and ")
			if !isInteractive() {
				return fmt.Errorf("did not return worktree %s: it has %s. Re-run with --yes to discard them", name, what)
			}
			fmt.Fprintf(os.Stderr, "🌳 Worktree %s has %s.\n", name, what)
			ok, err := confirm("Discard them and return it to the pool?", true)
			if err != nil || !ok {
				fmt.Fprintf(os.Stderr, "🌳 Kept worktree %s.\n", name)
				return nil
			}
		}

		if err := git.DetachWorktree(wtPath); err != nil {
			return fmt.Errorf("failed to detach worktree HEAD: %w", err)
		}
	}

	killLingeringProcesses(wtPath)

	if err := pool.Release(poolDir, wtPath); err != nil {
		return fmt.Errorf("failed to return worktree %s: %w", name, err)
	}

	message := fmt.Sprintf("🌳 Worktree %s returned to the pool.", name)
	if branch != "" {
		message += fmt.Sprintf(" Branch %s is kept.", branch)
	}
	fmt.Fprintln(os.Stderr, message)
	if shellInside(wtPath) {
		repoRoot, _ := git.FindMainRepoRootFrom(wtPath)
		printLeaveHint(os.Stderr, wtPath, repoRoot, fmt.Sprintf("in worktree %s, so awt will not hand it out until you leave", name))
	}
	return nil
}
