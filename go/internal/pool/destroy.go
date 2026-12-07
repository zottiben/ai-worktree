package pool

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zottiben/ai-worktree/go/internal/git"
	"github.com/zottiben/ai-worktree/go/internal/hooks"
	"github.com/zottiben/ai-worktree/go/internal/process"
)

// DestroyClass is the safety classification of a worktree considered for
// destruction. A worktree is disposable only when removing it loses nothing:
// it is unleased, idle and clean, and every commit it holds is on a branch, tag
// or remote-tracking ref. The branch itself is never deleted.
type DestroyClass string

const (
	// DestroyDisposable means nothing is lost by removing the worktree.
	DestroyDisposable DestroyClass = "disposable"
	// DestroyLeased means the worktree carries a durable lease.
	DestroyLeased DestroyClass = "leased"
	// DestroyInUse means an owner reservation or a live process other than the
	// caller and its ancestors is using it.
	DestroyInUse DestroyClass = "in-use"
	// DestroyDirty means the working tree has uncommitted (tracked or untracked)
	// changes.
	DestroyDirty DestroyClass = "dirty"
	// DestroyUnbranched means HEAD has commits that no branch, tag or
	// remote-tracking ref contains, so removing the worktree loses them.
	DestroyUnbranched DestroyClass = "unbranched-commits"
	// DestroyUnverified means awt could not check what would be lost (backing
	// repository missing, or status/commits could not be read). It is treated as
	// a risk because removing it may lose data.
	DestroyUnverified DestroyClass = "unverified"
)

// DestroyRisks lists every class that makes a worktree more than disposable.
func DestroyRisks() []DestroyClass {
	return []DestroyClass{DestroyLeased, DestroyInUse, DestroyDirty, DestroyUnbranched, DestroyUnverified}
}

// destroyGracePeriod bounds how long destruction waits for lingering worktree
// processes to exit after SIGTERM before escalating, matching `get`/`return`.
const destroyGracePeriod = 2 * time.Second

var findProcessesInWorktree = process.FindOtherProcessesInWorktree
var terminateWorktreeProcesses = process.TerminateWorktreeProcesses

type destroyReservation struct {
	worktree               WorktreeEntry
	originalOwnerPID       int32
	originalOwnerStartedAt int64
}

// DestroyTarget describes one worktree considered for destruction.
type DestroyTarget struct {
	Name  string
	Path  string
	Bytes int64
	// Class is the first safety class assigned to the target, kept for simple
	// callers and stable grouping.
	Class DestroyClass
	// Classes lists every safety class assigned to the target. A worktree can be
	// leased and dirty, for example.
	Classes   []DestroyClass
	Processes []process.ProcessInfo
	// Risks describes, one entry per risky class, what removing the worktree
	// would lose or interrupt (e.g. "uncommitted changes" or "leased by ci").
	Risks []string
	// Branch is the branch checked out in the worktree. Destroy keeps it.
	Branch string
}

// DestroySkip records a worktree left in place and why.
type DestroySkip struct {
	Target DestroyTarget
	// NeedsConfirmation marks a single worktree kept only because its risks
	// were not accepted. Accepting them (--yes, or answering the prompt)
	// removes it.
	NeedsConfirmation bool
	// NameRequired marks a worktree a bulk pool destroy kept because removing
	// it would lose something. Only a destroy that names it can remove it.
	NameRequired bool
	// Reason explains any other skip, e.g. a worktree re-acquired during the
	// pre-destroy hook or processes that would not stop.
	Reason string
}

// DestroyResult reports what a plan would remove (dry run) or did remove.
type DestroyResult struct {
	// Planned lists the removable targets: previewed in a dry run, attempted
	// otherwise.
	Planned []DestroyTarget
	// Destroyed lists targets actually removed (empty on a dry run).
	Destroyed []DestroyTarget
	// Skipped lists targets left in place and why.
	Skipped []DestroySkip
	// PlannedBytes is the reclaimable size of Planned.
	PlannedBytes int64
	// FreedBytes is the size freed by Destroyed.
	FreedBytes int64
}

// DestroyOptions controls what a destroy may remove. A disposable worktree is
// always removable; anything at risk needs its risks accepted.
type DestroyOptions struct {
	// DryRun classifies and previews without removing anything.
	DryRun bool
	// Accepted lists the risks the caller agreed to, usually after the user
	// confirmed them. A named worktree is removed only when every risk it has at
	// removal time is accepted, so a risk that appears after the confirmation
	// keeps it in place. A bulk pool destroy ignores Accepted and removes only
	// disposable worktrees.
	Accepted []DestroyClass
	// PreDestroy is the hook command list to run before deleting each worktree.
	PreDestroy []string
}

// DestroyWorktree plans or removes a single named managed worktree. Risks that
// were not accepted are reported as skips, not errors.
func DestroyWorktree(poolDir, worktreePath string, opts DestroyOptions) (DestroyResult, error) {
	var target *WorktreeEntry
	if err := WithStateLock(poolDir, func() error {
		state, err := ReadState(poolDir)
		if err != nil {
			return err
		}
		state = healState(state)
		if err := WriteState(poolDir, state); err != nil {
			return err
		}
		for i := range state.Worktrees {
			if state.Worktrees[i].Path == worktreePath {
				entry := state.Worktrees[i]
				target = &entry
				break
			}
		}
		return nil
	}); err != nil {
		return DestroyResult{}, err
	}
	if target == nil {
		return DestroyResult{}, fmt.Errorf("worktree %s is not managed by awt", worktreePath)
	}

	return planAndDestroy(poolDir, []WorktreeEntry{*target}, true, opts)
}

// DestroyPool plans or removes every managed worktree in poolDir (the bulk
// `--all` path). It removes only disposable worktrees: anything at risk,
// including every leased worktree, must be destroyed by name.
func DestroyPool(poolDir string, opts DestroyOptions) (DestroyResult, error) {
	var targets []WorktreeEntry
	if err := WithStateLock(poolDir, func() error {
		state, err := ReadState(poolDir)
		if err != nil {
			return err
		}
		state = healState(state)
		if err := WriteState(poolDir, state); err != nil {
			return err
		}
		targets = append([]WorktreeEntry(nil), state.Worktrees...)
		return nil
	}); err != nil {
		return DestroyResult{}, err
	}

	return planAndDestroy(poolDir, targets, false, opts)
}

func planAndDestroy(poolDir string, targets []WorktreeEntry, named bool, opts DestroyOptions) (DestroyResult, error) {
	repoRoot := resolvePoolRepoRoot(targets)

	var result DestroyResult
	var removable []DestroyTarget
	for _, wt := range targets {
		target := classifyForDestroy(wt)
		measureDestroySize(&target)
		ok, skip := opts.allows(target, named)
		if ok {
			removable = append(removable, target)
		} else {
			result.Skipped = append(result.Skipped, skip)
		}
	}
	sortDestroyTargets(removable)
	sortDestroySkips(result.Skipped)
	result.Planned = removable
	for _, t := range removable {
		result.PlannedBytes += t.Bytes
	}

	if opts.DryRun {
		return result, nil
	}

	destroyed, execSkips, err := executeDestroy(poolDir, removable, repoRoot, named, opts)
	if err != nil {
		return DestroyResult{}, err
	}
	result.Destroyed = destroyed
	for _, t := range destroyed {
		result.FreedBytes += t.Bytes
	}
	result.Skipped = append(result.Skipped, execSkips...)
	return result, nil
}

// allows reports whether opts authorize removing target, returning a populated
// DestroySkip otherwise.
func (opts DestroyOptions) allows(target DestroyTarget, named bool) (bool, DestroySkip) {
	if target.hasClass(DestroyDisposable) {
		return true, DestroySkip{}
	}
	if !named {
		return false, DestroySkip{Target: target, NameRequired: true}
	}
	for _, class := range target.Classes {
		if !slices.Contains(opts.Accepted, class) {
			return false, DestroySkip{Target: target, NeedsConfirmation: true}
		}
	}
	return true, DestroySkip{}
}

// classifyForDestroy determines what removing a managed worktree would lose,
// using the same safety primitives as prune (ownerAlive,
// process.FindOtherProcessesInWorktree, backingRepositoryMissing, git.IsDirty)
// plus git.UnbranchedCommits. The caller and its ancestors do not count as
// using the worktree, so a destroy run from inside it is not blocked by its own
// shell.
func classifyForDestroy(wt WorktreeEntry) DestroyTarget {
	target := DestroyTarget{Name: wt.Name, Path: wt.Path}

	if wt.Leased {
		risk := "a lease"
		if wt.LeaseHolder != "" {
			risk = "a lease held by " + wt.LeaseHolder
		}
		target.addClass(DestroyLeased, risk)
	}

	procs, procErr := findProcessesInWorktree(wt.Path)
	if ownerAlive(wt) && !ownedByCaller(wt) || len(procs) > 0 {
		target.Processes = procs
		target.addClass(DestroyInUse, inUseRisk(procs))
	}
	if procErr != nil {
		target.addClass(DestroyInUse, "processes awt cannot check ("+procErr.Error()+")")
	}

	if orphaned, detail := backingRepositoryMissing(wt.Path); orphaned {
		target.addClass(DestroyUnverified, "work awt cannot check (backing repository missing: "+detail+")")
		return finalizeDestroyTarget(target)
	}

	if branch, err := git.CurrentBranch(wt.Path); err == nil {
		target.Branch = branch
	}

	dirty, err := git.IsDirty(wt.Path)
	if err != nil {
		target.addClass(DestroyUnverified, "changes awt cannot check ("+err.Error()+")")
		return finalizeDestroyTarget(target)
	} else if dirty {
		target.addClass(DestroyDirty, "uncommitted changes")
	}

	commits, err := git.UnbranchedCommits(wt.Path)
	if err != nil {
		target.addClass(DestroyUnverified, "commits awt cannot check ("+err.Error()+")")
	} else if commits == 1 {
		target.addClass(DestroyUnbranched, "1 commit on no branch")
	} else if commits > 1 {
		target.addClass(DestroyUnbranched, fmt.Sprintf("%d commits on no branch", commits))
	}

	return finalizeDestroyTarget(target)
}

// ownedByCaller reports whether the worktree's owner reservation belongs to
// this process or one of its ancestors, such as the `awt get` subshell the
// destroy was typed into.
func ownedByCaller(wt WorktreeEntry) bool {
	own, err := process.Lineage()
	if err != nil {
		return false
	}
	_, ok := own[wt.OwnerPID]
	return ok
}

func inUseRisk(procs []process.ProcessInfo) string {
	if len(procs) == 0 {
		return "a running awt session"
	}
	names := make([]string, len(procs))
	for i, p := range procs {
		names[i] = p.String()
	}
	return "processes that will be stopped: " + strings.Join(names, ", ")
}

func (target *DestroyTarget) addClass(class DestroyClass, risk string) {
	if target.hasClass(class) {
		return
	}
	target.Classes = append(target.Classes, class)
	if target.Class == "" {
		target.Class = class
	}
	if risk != "" {
		target.Risks = append(target.Risks, risk)
	}
}

func finalizeDestroyTarget(target DestroyTarget) DestroyTarget {
	if len(target.Classes) == 0 {
		target.addClass(DestroyDisposable, "")
	}
	return target
}

func (target DestroyTarget) hasClass(class DestroyClass) bool {
	return slices.Contains(target.Classes, class)
}

// executeDestroy removes the planned worktrees with the same two-phase
// reservation prune and the legacy destroy used: it stamps a destroy reservation
// under the state lock, runs pre-destroy hooks with the lock released, then
// removes only the worktrees whose reservation is still intact. A worktree
// re-acquired during its hook (its reservation superseded) is left in place.
func executeDestroy(poolDir string, removable []DestroyTarget, repoRoot string, named bool, opts DestroyOptions) ([]DestroyTarget, []DestroySkip, error) {
	if len(removable) == 0 {
		return nil, nil, nil
	}

	plannedByPath := make(map[string]DestroyTarget, len(removable))
	for _, t := range removable {
		plannedByPath[t.Path] = t
	}

	var reserved []destroyReservation
	var skips []DestroySkip
	if err := WithStateLock(poolDir, func() error {
		state, err := ReadState(poolDir)
		if err != nil {
			return err
		}
		state = healState(state)
		for i := range state.Worktrees {
			if _, ok := plannedByPath[state.Worktrees[i].Path]; !ok {
				continue
			}
			current := classifyForDestroy(state.Worktrees[i])
			if planned, ok := plannedByPath[current.Path]; ok && current.Bytes == 0 {
				current.Bytes = planned.Bytes
			}
			if state.Worktrees[i].Destroying && ownerAlive(state.Worktrees[i]) {
				skips = append(skips, DestroySkip{Target: current, Reason: "reserved by another destroy"})
				continue
			}
			ok, skip := opts.allows(current, named)
			if !ok {
				skips = append(skips, skip)
				continue
			}
			reservation, err := reserveDestroyReservation(&state.Worktrees[i])
			if err != nil {
				return err
			}
			reserved = append(reserved, reservation)
			plannedByPath[current.Path] = current
		}
		return WriteState(poolDir, state)
	}); err != nil {
		return nil, nil, err
	}

	for _, wt := range reserved {
		hooks.Run(opts.PreDestroy, wt.worktree.Path, os.Stdout, os.Stderr)
	}

	var destroyed []DestroyTarget
	if err := WithStateLock(poolDir, func() error {
		state, err := ReadState(poolDir)
		if err != nil {
			return err
		}

		removed := make(map[string]struct{}, len(reserved))
		for _, reservation := range reserved {
			idx := -1
			for i := range state.Worktrees {
				if state.Worktrees[i].Path == reservation.worktree.Path {
					idx = i
					break
				}
			}
			if idx == -1 {
				continue
			}
			if !sameDestroyReservation(state.Worktrees[idx], reservation.worktree) {
				// Re-acquired during the pre-destroy hook; never remove it.
				superseded := plannedByPath[reservation.worktree.Path]
				skips = append(skips, DestroySkip{Target: superseded, Reason: "re-acquired during pre-destroy hook"})
				continue
			}

			path := state.Worktrees[idx].Path
			currentEntry := state.Worktrees[idx]
			restoreOriginalOwnerReservation(&currentEntry, reservation)
			current := classifyForDestroy(currentEntry)
			measureDestroySize(&current)
			if planned, ok := plannedByPath[path]; ok && current.Bytes == 0 {
				current.Bytes = planned.Bytes
			}
			ok, skip := opts.allows(current, named)
			if !ok {
				restoreOriginalOwnerReservation(&state.Worktrees[idx], reservation)
				skips = append(skips, skip)
				continue
			}

			if current.hasClass(DestroyInUse) {
				if _, err := terminateWorktreeProcesses(path, destroyGracePeriod); err != nil {
					restoreOriginalOwnerReservation(&state.Worktrees[idx], reservation)
					skips = append(skips, DestroySkip{Target: current, Reason: "could not terminate worktree processes: " + err.Error()})
					continue
				}
				survivors, err := findProcessesInWorktree(path)
				if err != nil {
					restoreOriginalOwnerReservation(&state.Worktrees[idx], reservation)
					skips = append(skips, DestroySkip{Target: current, Reason: "could not verify worktree processes stopped: " + err.Error()})
					continue
				}
				if len(survivors) > 0 {
					restoreOriginalOwnerReservation(&state.Worktrees[idx], reservation)
					current.Processes = survivors
					skips = append(skips, DestroySkip{Target: current, Reason: "worktree processes still running after termination"})
					continue
				}
			}

			if err := removeManagedWorktree(repoRoot, path); err != nil {
				restoreOriginalOwnerReservation(&state.Worktrees[idx], reservation)
				skips = append(skips, DestroySkip{Target: current, Reason: err.Error()})
				continue
			}
			removed[path] = struct{}{}
			destroyed = append(destroyed, current)
		}

		kept := state.Worktrees[:0]
		for _, wt := range state.Worktrees {
			if _, ok := removed[wt.Path]; !ok {
				kept = append(kept, wt)
			}
		}
		state.Worktrees = kept
		return WriteState(poolDir, state)
	}); err != nil {
		return nil, nil, err
	}

	sortDestroyTargets(destroyed)
	sortDestroySkips(skips)
	return destroyed, skips, nil
}

func reserveDestroyReservation(wt *WorktreeEntry) (destroyReservation, error) {
	reservation := destroyReservation{
		originalOwnerPID:       wt.OwnerPID,
		originalOwnerStartedAt: wt.OwnerStartedAt,
	}
	wt.Destroying = true
	if err := reserveOwner(wt); err != nil {
		return destroyReservation{}, err
	}
	reservation.worktree = *wt
	return reservation, nil
}

func restoreOriginalOwnerReservation(wt *WorktreeEntry, reservation destroyReservation) {
	wt.Destroying = false
	wt.OwnerPID = reservation.originalOwnerPID
	wt.OwnerStartedAt = reservation.originalOwnerStartedAt
}

// removeManagedWorktree deletes a worktree's git registration (when its backing
// repository is still present) and its numbered container directory. git removal
// uses --force because destroy deliberately removes dirty or unverified
// worktrees once the caller has accepted the risk.
func removeManagedWorktree(repoRoot, path string) error {
	orphaned, _ := backingRepositoryMissing(path)
	if !orphaned {
		removeRepoRoot := repoRoot
		if removeRepoRoot == "" {
			resolvedRoot, err := git.FindMainRepoRootFrom(path)
			if err != nil {
				return fmt.Errorf("cannot resolve repository for worktree removal: %w", err)
			}
			removeRepoRoot = resolvedRoot
		}
		if err := git.RemoveWorktree(removeRepoRoot, path); err != nil {
			return fmt.Errorf("git refused to remove worktree: %w", err)
		}
	}
	container, err := removableWorktreeContainer(path)
	if err != nil {
		return fmt.Errorf("refusing unsafe cleanup path: %w", err)
	}
	if err := os.RemoveAll(container); err != nil {
		return fmt.Errorf("could not remove worktree directory: %w", err)
	}
	return nil
}

// resolvePoolRepoRoot derives the owning repository from the first target whose
// backing repository is still present. A pool is per-repository, so one root
// applies to every worktree in it.
func resolvePoolRepoRoot(targets []WorktreeEntry) string {
	for _, wt := range targets {
		if orphaned, _ := backingRepositoryMissing(wt.Path); orphaned {
			continue
		}
		if root, err := git.FindMainRepoRootFrom(wt.Path); err == nil {
			return root
		}
	}
	return ""
}

func measureDestroySize(target *DestroyTarget) {
	container, err := removableWorktreeContainer(target.Path)
	if err != nil {
		return
	}
	if bytes, err := dirSize(container); err == nil {
		target.Bytes = bytes
	}
}

func sortDestroyTargets(targets []DestroyTarget) {
	sort.SliceStable(targets, func(i, j int) bool {
		return lessByWorktreeName(targets[i].Name, targets[j].Name)
	})
}

func sortDestroySkips(skips []DestroySkip) {
	sort.SliceStable(skips, func(i, j int) bool {
		if skips[i].Target.Class != skips[j].Target.Class {
			return skips[i].Target.Class < skips[j].Target.Class
		}
		return lessByWorktreeName(skips[i].Target.Name, skips[j].Target.Name)
	})
}

func lessByWorktreeName(a, b string) bool {
	na, ea := strconv.Atoi(a)
	nb, eb := strconv.Atoi(b)
	if ea == nil && eb == nil {
		return na < nb
	}
	return a < b
}
