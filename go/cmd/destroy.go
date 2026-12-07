package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zottiben/ai-worktree/go/internal/config"
	"github.com/zottiben/ai-worktree/go/internal/git"
	"github.com/zottiben/ai-worktree/go/internal/pool"
	"github.com/zottiben/ai-worktree/go/internal/ui"
)

var (
	destroyAll    bool
	destroyYes    bool
	destroyDryRun bool
	destroyJSON   bool
	// Accepted and ignored so scripts and agents that learned the old per-risk
	// flags keep working; --yes covers them now.
	destroyRetiredFlags [3]bool
)

var destroyCmd = &cobra.Command{
	Use:   "destroy [name|path]",
	Short: "Remove a worktree you have finished with",
	Long: `Remove a worktree you have finished with.

  awt destroy                      Destroy the worktree you are in.
  awt destroy <name>               Destroy a worktree in the current repo's pool.
  awt destroy <worktree-path>      Destroy exactly one worktree by path.
  awt destroy <pool-path> --all    Destroy every worktree in THAT pool that has
                                   nothing to lose.

Names are those shown by 'awt status', e.g. 'awt destroy 5'. Existing relative
paths are treated as paths, not names; use ./path to explicitly name a path.

The branch checked out in the worktree is kept, so committed work on a branch
is never lost. If destroying the worktree would lose or interrupt something -
uncommitted changes, commits on no branch, a lease or running processes -
destroy lists it and asks first. Processes are stopped before removal; the
shell or agent that runs destroy is never stopped. Pass --yes to skip the
question. Without a terminal to ask on, destroy fails instead of asking.

--all asks once before removing several worktrees and never removes one with
something to lose; destroy those by name.`,
	Args: cobra.MaximumNArgs(1),
	RunE: destroyRunE,
}

func init() {
	destroyCmd.Flags().BoolVar(&destroyAll, "all", false, "Destroy every worktree in the named pool that has nothing to lose (requires a pool path)")
	destroyCmd.Flags().BoolVarP(&destroyYes, "yes", "y", false, "Do not ask; destroy even if work would be lost")
	destroyCmd.Flags().BoolVarP(&destroyYes, "force", "f", false, "Same as --yes")
	destroyCmd.Flags().BoolVar(&destroyDryRun, "dry-run", false, "Show what would be destroyed and remove nothing")
	destroyCmd.Flags().BoolVar(&destroyJSON, "json", false, "Emit machine-readable JSON to stdout; never asks")
	for i, name := range []string{"include-unlanded", "include-in-use", "include-leased"} {
		destroyCmd.Flags().BoolVar(&destroyRetiredFlags[i], name, false, "")
		_ = destroyCmd.Flags().MarkDeprecated(name, "destroy lists what would be lost and asks; pass --yes to skip the question")
	}
	rootCmd.AddCommand(destroyCmd)
}

func destroyRunE(cmd *cobra.Command, args []string) error {
	preDestroy, err := destroyPreDestroyHooks()
	if err != nil {
		return err
	}
	opts := pool.DestroyOptions{DryRun: destroyDryRun, PreDestroy: preDestroy}

	if destroyAll {
		if len(args) == 0 {
			return errors.New("--all requires a pool path; name the pool to clear, e.g. 'awt destroy . --all'")
		}
		poolDir, err := resolveDestroyPoolFromTarget(args[0])
		if err != nil {
			return err
		}
		return destroyPoolRunE(poolDir, opts)
	}

	poolDir, wtPath, err := resolveCurrentOrTarget(args)
	if err != nil {
		return err
	}
	inside := shellInside(wtPath)
	repoRoot, _ := git.FindMainRepoRootFrom(wtPath)

	if destroyYes {
		opts.Accepted = pool.DestroyRisks()
	}
	result, err := pool.DestroyWorktree(poolDir, wtPath, opts)
	if err != nil {
		return err
	}
	if skip, ok := confirmationNeeded(result); ok && !opts.DryRun && !destroyJSON && isInteractive() {
		printDestroyRisks(os.Stderr, skip.Target)
		yes, err := confirm(fmt.Sprintf("Destroy worktree %s anyway?", skip.Target.Name), false)
		if err != nil || !yes {
			fmt.Fprintf(os.Stderr, "🌳 Kept worktree %s.\n", skip.Target.Name)
			return nil
		}
		opts.Accepted = skip.Target.Classes
		if result, err = pool.DestroyWorktree(poolDir, wtPath, opts); err != nil {
			return err
		}
	}

	if destroyJSON {
		if err := writeJSON(os.Stdout, destroyResultToJSON(result, opts.DryRun)); err != nil {
			return err
		}
		return destroySingleExit(result, opts)
	}
	printDestroyWorktree(os.Stdout, result, opts)
	if len(result.Destroyed) > 0 && inside {
		printLeaveHint(os.Stderr, wtPath, repoRoot, "in the removed directory")
	}
	return destroySingleExit(result, opts)
}

// destroyPoolRunE removes the disposable worktrees of one pool. It shows them
// and asks once first, because it removes more than one worktree.
func destroyPoolRunE(poolDir string, opts pool.DestroyOptions) error {
	scope := ui.PrettyPath(poolDir)
	if !opts.DryRun && !destroyYes {
		plan, err := pool.DestroyPool(poolDir, pool.DestroyOptions{DryRun: true})
		if err != nil {
			return err
		}
		if len(plan.Planned) > 0 {
			if destroyJSON || !isInteractive() {
				if destroyJSON {
					if err := writeJSON(os.Stdout, destroyResultToJSON(plan, true)); err != nil {
						return err
					}
				} else {
					printDestroyPool(os.Stdout, plan, pool.DestroyOptions{DryRun: true}, scope)
				}
				return fmt.Errorf("did not destroy %d %s: re-run with --yes to confirm",
					len(plan.Planned), plural("worktree", len(plan.Planned)))
			}
			printDestroyPool(os.Stderr, plan, pool.DestroyOptions{DryRun: true}, scope)
			yes, err := confirm(fmt.Sprintf("Destroy %d %s?", len(plan.Planned), plural("worktree", len(plan.Planned))), false)
			if err != nil || !yes {
				fmt.Fprintln(os.Stderr, "🌳 Nothing destroyed.")
				return nil
			}
		}
	}

	result, err := pool.DestroyPool(poolDir, opts)
	if err != nil {
		return err
	}
	if destroyJSON {
		return writeJSON(os.Stdout, destroyResultToJSON(result, opts.DryRun))
	}
	printDestroyPool(os.Stdout, result, opts, scope)
	return nil
}

// confirmationNeeded returns the skip of a single worktree that was kept only
// because its risks were not accepted.
func confirmationNeeded(result pool.DestroyResult) (pool.DestroySkip, bool) {
	if len(result.Destroyed) > 0 || len(result.Skipped) != 1 || !result.Skipped[0].NeedsConfirmation {
		return pool.DestroySkip{}, false
	}
	return result.Skipped[0], true
}

// destroyPreDestroyHooks returns the user-level pre_destroy hooks. Destroy can
// target a pool in another repository, and pre_destroy hooks are user-level
// only, so it always loads them globally.
func destroyPreDestroyHooks() ([]string, error) {
	cfg, err := config.LoadGlobal()
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}
	return cfg.Hooks.PreDestroy, nil
}

// resolveDestroyPoolFromTarget resolves the pool named by a --all target. The
// target may be the pool directory itself, a worktree inside a pool, or a
// repository (resolved via its awt config).
func resolveDestroyPoolFromTarget(targetPath string) (string, error) {
	abs, err := filepath.Abs(targetPath)
	if err != nil {
		return "", err
	}
	if pool.IsPoolDir(abs) {
		return abs, nil
	}
	if candidate := filepath.Dir(filepath.Dir(abs)); pool.IsPoolDir(candidate) {
		return candidate, nil
	}

	repoRoot, err := git.FindMainRepoRootFrom(abs)
	if err != nil {
		return "", fmt.Errorf("cannot resolve an awt pool from %s: not a pool directory or git repository", targetPath)
	}
	cfg, err := config.Load(repoRoot)
	if err != nil {
		return "", fmt.Errorf("failed to load config: %w", err)
	}
	return config.ResolvePoolDir(repoRoot, cfg.Root)
}

// destroySingleExit makes a single destruction fail loudly when the worktree
// was not removed, so scripts and agents notice.
func destroySingleExit(result pool.DestroyResult, opts pool.DestroyOptions) error {
	if opts.DryRun || len(result.Destroyed) > 0 || len(result.Skipped) == 0 {
		return nil
	}
	skip := result.Skipped[0]
	if skip.NeedsConfirmation {
		return fmt.Errorf("did not destroy worktree %s: it has %s. Re-run with --yes to destroy it anyway",
			skip.Target.Name, strings.Join(skip.Target.Risks, "; "))
	}
	return fmt.Errorf("did not destroy worktree %s: %s", skip.Target.Name, skip.Reason)
}

// printDestroyRisks lists what destroying target would lose or interrupt.
func printDestroyRisks(w io.Writer, target pool.DestroyTarget) {
	fmt.Fprintf(w, "🌳 Worktree %s (%s) has:\n", target.Name, ui.PrettyPath(target.Path))
	for _, risk := range target.Risks {
		fmt.Fprintf(w, "  - %s\n", risk)
	}
	if target.Branch != "" {
		fmt.Fprintf(w, "🌳 Branch %s is kept.\n", target.Branch)
	}
}

func printDestroyWorktree(w io.Writer, result pool.DestroyResult, opts pool.DestroyOptions) {
	if opts.DryRun {
		for _, t := range result.Planned {
			fmt.Fprintf(w, "🌳 Dry run: would destroy worktree %s (%s) and free %s.\n", t.Name, ui.PrettyPath(t.Path), formatBytes(t.Bytes))
			if len(t.Risks) > 0 {
				fmt.Fprintf(w, "🌳 It has %s.\n", strings.Join(t.Risks, "; "))
			}
		}
		for _, s := range result.Skipped {
			printDestroyRisks(w, s.Target)
			fmt.Fprintf(w, "🌳 'awt destroy %s' asks before destroying it; --yes skips the question.\n", s.Target.Name)
		}
		return
	}
	for _, t := range result.Destroyed {
		fmt.Fprintf(w, "🌳 Destroyed worktree %s (%s) and freed %s.", t.Name, ui.PrettyPath(t.Path), formatBytes(t.Bytes))
		if t.Branch != "" {
			fmt.Fprintf(w, " Branch %s is kept.", t.Branch)
		}
		fmt.Fprintln(w)
	}
}

func printDestroyPool(w io.Writer, result pool.DestroyResult, opts pool.DestroyOptions, scope string) {
	if opts.DryRun {
		if len(result.Planned) == 0 {
			fmt.Fprintf(w, "🌳 Nothing to destroy in %s.\n", scope)
			printDestroySkipped(w, result.Skipped)
			return
		}
		fmt.Fprintf(w, "🌳 Would destroy %d %s in %s and free %s:\n",
			len(result.Planned), plural("worktree", len(result.Planned)), scope, formatBytes(result.PlannedBytes))
		printDestroyTargets(w, result.Planned)
		printDestroySkipped(w, result.Skipped)
		return
	}

	if len(result.Destroyed) == 0 {
		fmt.Fprintf(w, "🌳 Nothing to destroy in %s.\n", scope)
		printDestroySkipped(w, result.Skipped)
		return
	}

	fmt.Fprintf(w, "🌳 Destroyed %d %s in %s and freed %s.\n",
		len(result.Destroyed), plural("worktree", len(result.Destroyed)), scope, formatBytes(result.FreedBytes))
	printDestroyTargets(w, result.Destroyed)
	printDestroySkipped(w, result.Skipped)
}

func printDestroyTargets(w io.Writer, targets []pool.DestroyTarget) {
	sizeWidth := 0
	sizes := make([]string, len(targets))
	for i, t := range targets {
		sizes[i] = formatBytes(t.Bytes)
		if len(sizes[i]) > sizeWidth {
			sizeWidth = len(sizes[i])
		}
	}

	for i, t := range targets {
		fmt.Fprintf(w, "  %-4s  %*s  %s", t.Name, sizeWidth, sizes[i], ui.PrettyPath(t.Path))
		if t.Branch != "" {
			fmt.Fprintf(w, "  (branch %s kept)", t.Branch)
		}
		fmt.Fprintln(w)
	}
}

func printDestroySkipped(w io.Writer, skipped []pool.DestroySkip) {
	if len(skipped) == 0 {
		return
	}

	fmt.Fprintf(w, "🌳 Kept %d %s:\n", len(skipped), plural("worktree", len(skipped)))
	for _, s := range skipped {
		fmt.Fprintf(w, "  %-4s  %s  %s\n", s.Target.Name, ui.PrettyPath(s.Target.Path), destroySkipHint(s))
	}
}

func destroySkipHint(s pool.DestroySkip) string {
	risks := strings.Join(s.Target.Risks, "; ")
	switch {
	case s.Reason != "":
		return s.Reason
	case s.NameRequired:
		return risks + "; to remove it anyway: awt destroy " + s.Target.Name
	case s.NeedsConfirmation:
		return risks + "; re-run with --yes to destroy it anyway"
	}
	return "left in place"
}
